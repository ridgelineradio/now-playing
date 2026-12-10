package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/kardianos/service"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

type Config struct {
	SlackBotToken   string           `json:"slack_bot_token"`
	SlackAppToken   string           `json:"slack_app_token"`
	ChannelID       string           `json:"channel_id"`
	FilePath        string           `json:"file_path"`
	LogFile         string           `json:"log_file"`
	MusicOne        MusicOneConfig   `json:"musicone"`
	PlayoutOne      PlayoutOneConfig `json:"playoutone"`
	CategoryMapping CategoryMapping  `json:"category_mapping"`
}

type MusicOneConfig struct {
	APIKey  string `json:"api_key"`
	BaseURL string `json:"base_url"` // optional, defaults to https://api.musicone.io
}

type PlayoutOneConfig struct {
	ConnectionString string `json:"connection_string"` // ODBC connection string for PlayoutONE's SQL Server database
	LookupQuery      string `json:"lookup_query"`      // optional, see defaultLookupQuery
}

type CategoryMapping struct {
	OnDownvote map[string]string `json:"on_downvote"`
	OnUpvote   map[string]string `json:"on_upvote"`
}

// fileWriter opens and closes the log file for each write operation
type fileWriter struct {
	logPath string
}

func (fw *fileWriter) Write(p []byte) (n int, err error) {
	f, err := os.OpenFile(fw.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return f.Write(p)
}

type program struct {
	exit   chan struct{}
	client *socketmode.Client
	api    *slack.Client
}

// categorySetter moves a cart into another category in MusicOne.
type categorySetter interface {
	SetCategory(ctx context.Context, cartID, category string) ([]StationMove, error)
}

var (
	config        Config
	logger        *log.Logger
	lastContent   string
	lastMessageTS string

	songCatalog  cartLookup
	musicOne     categorySetter
	serviceCtx   context.Context
	cancelServer context.CancelFunc
)

func main() {
	svcFlag := flag.String("service", "", "Control the system service (install, uninstall, start, stop)")
	flag.Parse()

	svcConfig := &service.Config{
		Name:        "NowPlayingBot",
		DisplayName: "Now Playing Slack Bot",
		Description: "Monitors a file and posts updates to Slack",
	}

	prg := &program{}
	s, err := service.New(prg, svcConfig)
	if err != nil {
		log.Fatal(err)
	}

	if *svcFlag != "" {
		err := service.Control(s, *svcFlag)
		if err != nil {
			log.Printf("Valid actions: %q\n", service.ControlAction)
			log.Fatal(err)
		}
		return
	}

	err = s.Run()
	if err != nil {
		log.Fatal(err)
	}
}

func (p *program) Start(s service.Service) error {
	if err := p.setup(); err != nil {
		// The log file isn't available yet, so report startup failures to the
		// system log (Windows Event Viewer) and stderr; otherwise Windows only
		// shows a generic "Incorrect function".
		if sl, lerr := s.SystemLogger(nil); lerr == nil {
			sl.Error(err.Error())
		}
		fmt.Fprintln(os.Stderr, err)
		return err
	}

	logger.Println("Starting Now Playing bot...")

	p.exit = make(chan struct{})

	serviceCtx, cancelServer = context.WithCancel(context.Background())
	songCatalog = &PlayoutOneDB{
		ConnectionString: config.PlayoutOne.ConnectionString,
		Query:            config.PlayoutOne.LookupQuery,
	}
	musicOne = NewMusicOneClient(config.MusicOne.BaseURL, config.MusicOne.APIKey)

	// Start should not block. Do the actual work async.
	go p.run()
	return nil
}

func (p *program) run() {
	// Initialize Slack client
	p.api = slack.New(
		config.SlackBotToken,
		slack.OptionAppLevelToken(config.SlackAppToken),
		slack.OptionLog(logger),
	)

	p.client = socketmode.New(p.api)

	// Handle Socket Mode events
	go handleSocketMode(p.client, p.api)

	// Monitor file for changes
	go monitorFile(p.api)

	// Start Socket Mode
	if err := p.client.Run(); err != nil {
		logger.Printf("Socket mode error: %v", err)
	}
}

func (p *program) Stop(s service.Service) error {
	logger.Println("Stopping Now Playing bot...")
	if cancelServer != nil {
		cancelServer()
	}
	close(p.exit)
	return nil
}

func (p *program) setup() error {
	if err := loadConfig(); err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	if err := setupLogging(); err != nil {
		return fmt.Errorf("failed to setup logging: %w", err)
	}
	return nil
}

func loadConfig() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}
	exeDir := filepath.Dir(exePath)
	configPath := filepath.Join(exeDir, "config.json")

	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}

	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("failed to parse %s: %s", configPath, describeJSONError(data, err))
	}

	return nil
}

// describeJSONError adds the line and column to JSON syntax/type errors.
// The most common mistake is a single backslash in a Windows path
// ("localhost\p1sqlexpress" must be written with two backslashes).
func describeJSONError(data []byte, err error) string {
	var offset int64 = -1
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		offset = syn.Offset
	case errors.As(err, &typ):
		offset = typ.Offset
	}
	if offset < 0 {
		return err.Error()
	}
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	before := string(data[:offset])
	line := strings.Count(before, "\n") + 1
	col := len(before) - strings.LastIndex(before, "\n")
	msg := fmt.Sprintf("%v (line %d, column %d)", err, line, col)
	if strings.Contains(err.Error(), "invalid character") && strings.Contains(err.Error(), "escape") {
		msg += " - backslashes in JSON strings must be doubled, e.g. C:\\\\path or localhost\\\\p1sqlexpress"
	}
	return msg
}

func setupLogging() error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	exeDir := filepath.Dir(exePath)
	logPath := filepath.Join(exeDir, config.LogFile)

	// Use custom writer that opens/closes file for each write
	writer := &fileWriter{logPath: logPath}
	logger = log.New(writer, "", log.LstdFlags)
	return nil
}

func monitorFile(api *slack.Client) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		logger.Printf("Failed to create watcher: %v", err)
		return
	}
	defer watcher.Close()

	// Watch the directory containing the file
	dir := filepath.Dir(config.FilePath)
	if err := watcher.Add(dir); err != nil {
		logger.Printf("Failed to watch directory %s: %v", dir, err)
		return
	}

	logger.Printf("Monitoring file: %s", config.FilePath)

	// Read initial content
	if content, err := os.ReadFile(config.FilePath); err == nil {
		lastContent = string(content)
	}

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			// Check if the event is for our target file
			if filepath.Clean(event.Name) == filepath.Clean(config.FilePath) {
				if event.Op&fsnotify.Write == fsnotify.Write {
					handleFileChange(api)
				}
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			logger.Printf("Watcher error: %v", err)
		}
	}
}

func handleFileChange(api *slack.Client) {
	// Small delay to ensure file write is complete
	time.Sleep(100 * time.Millisecond)

	content, err := os.ReadFile(config.FilePath)
	if err != nil {
		logger.Printf("Failed to read file: %v", err)
		return
	}

	newContent := string(content)
	if newContent == lastContent {
		return // No actual change
	}

	lastContent = newContent
	postToSlack(api, newContent)
}

func postToSlack(api *slack.Client, content string) {
	message := fmt.Sprintf(":musical_note: Now playing: %s", content)

	_, timestamp, err := api.PostMessage(
		config.ChannelID,
		slack.MsgOptionText(message, false),
	)

	if err != nil {
		logger.Printf("Failed to post message to Slack: %v", err)
		return
	}

	lastMessageTS = timestamp
	logger.Printf("Posted to Slack: %s", message)
}

func handleSocketMode(client *socketmode.Client, api *slack.Client) {
	for evt := range client.Events {
		switch evt.Type {
		case socketmode.EventTypeEventsAPI:
			eventsAPI, ok := evt.Data.(slackevents.EventsAPIEvent)
			if !ok {
				logger.Printf("Unexpected event type: %v", evt.Data)
				continue
			}

			client.Ack(*evt.Request)

			logger.Printf("Received event type: %s", eventsAPI.InnerEvent.Type)

			switch ev := eventsAPI.InnerEvent.Data.(type) {
			case *slackevents.ReactionAddedEvent:
				logger.Printf("ReactionAddedEvent received")
				handleReaction(api, ev, true)
			case *slackevents.ReactionRemovedEvent:
				logger.Printf("ReactionRemovedEvent received")
				handleReactionRemoved(api, ev)
			default:
				logger.Printf("Unhandled event type: %T", ev)
			}

		case socketmode.EventTypeConnecting:
			logger.Println("Connecting to Slack...")

		case socketmode.EventTypeConnectionError:
			logger.Println("Connection failed. Retrying...")

		case socketmode.EventTypeConnected:
			logger.Println("Connected to Slack via Socket Mode")
		}
	}
}

func handleReaction(api *slack.Client, event *slackevents.ReactionAddedEvent, added bool) {
	action := "added"
	if !added {
		action = "removed"
	}

	logger.Printf("Reaction %s %s by user %s on message %s in channel %s",
		event.Reaction, action, event.User, event.Item.Timestamp, event.Item.Channel)

	// Fetch the message to get the song info
	messageText, err := getMessageText(api, event.Item.Channel, event.Item.Timestamp)
	if err != nil {
		logger.Printf("Failed to fetch message: %v", err)
		return
	}

	// Parse song name from message (strip ":musical_note: Now playing: " prefix)
	song := parseSongFromMessage(messageText)
	if song == "" {
		logger.Printf("Could not parse song from message: %s", messageText)
		return
	}

	// Handle thumbs up and thumbs down
	switch event.Reaction {
	case "+1", "thumbsup":
		logger.Printf("Thumbs up for: %s", song)
		go func() {
			if err := updateSongCategory(serviceCtx, song, config.CategoryMapping.OnUpvote, songCatalog, musicOne); err != nil {
				logger.Printf("Failed to update category for upvote: %v", err)
			}
		}()
	case "-1", "thumbsdown":
		logger.Printf("Thumbs down for: %s", song)
		go func() {
			if err := updateSongCategory(serviceCtx, song, config.CategoryMapping.OnDownvote, songCatalog, musicOne); err != nil {
				logger.Printf("Failed to update category for downvote: %v", err)
			}
		}()
	}
}

func handleReactionRemoved(api *slack.Client, event *slackevents.ReactionRemovedEvent) {
	logger.Printf("Reaction %s removed by user %s on message %s",
		event.Reaction, event.User, event.Item.Timestamp)
}

func getMessageText(api *slack.Client, channelID, timestamp string) (string, error) {
	params := &slack.GetConversationHistoryParameters{
		ChannelID: channelID,
		Inclusive: true,
		Latest:    timestamp,
		Oldest:    timestamp,
		Limit:     1,
	}

	history, err := api.GetConversationHistory(params)
	if err != nil {
		return "", fmt.Errorf("failed to get conversation history: %w", err)
	}

	if len(history.Messages) == 0 {
		return "", fmt.Errorf("message not found")
	}

	return history.Messages[0].Text, nil
}

func parseSongFromMessage(messageText string) string {
	// Remove ":musical_note: Now playing: " prefix
	prefix := ":musical_note: Now playing: "
	if len(messageText) > len(prefix) && messageText[:len(prefix)] == prefix {
		return messageText[len(prefix):]
	}

	// Fallback: try without emoji
	prefix = "Now playing: "
	if len(messageText) > len(prefix) && messageText[:len(prefix)] == prefix {
		return messageText[len(prefix):]
	}

	return ""
}

func parseSongInfo(song string) (artist, title string, err error) {
	// Expected format: "Artist - Title"
	parts := strings.SplitN(song, " - ", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid song format, expected 'Artist - Title'")
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

// updateSongCategory finds the song's cart and current category in PlayoutONE,
// maps the category through categoryMap, and pushes the new category to
// MusicOne Cloud. Songs whose current category is not in the map are left alone.
func updateSongCategory(ctx context.Context, song string, categoryMap map[string]string, catalog cartLookup, m1 categorySetter) error {
	artist, title, err := parseSongInfo(song)
	if err != nil {
		return fmt.Errorf("failed to parse song info: %w", err)
	}

	logger.Printf("Looking up cart for artist='%s', title='%s'", artist, title)

	info, err := catalog.Lookup(ctx, artist, title)
	if errors.Is(err, errCartNotFound) {
		logger.Printf("Song not found in PlayoutONE: %s - %s", artist, title)
		return nil
	}
	if err != nil {
		return err
	}

	logger.Printf("Cart: %s, Current category: %s", info.CartID, info.Category)

	newCategory, exists := lookupCategory(categoryMap, info.Category)
	if !exists {
		logger.Printf("Current category '%s' not in mapping, skipping update", info.Category)
		return nil
	}

	logger.Printf("Moving cart %s from '%s' to '%s' in MusicOne", info.CartID, info.Category, newCategory)

	moves, err := m1.SetCategory(ctx, info.CartID, newCategory)
	if errors.Is(err, errCartNotInMusicOne) {
		logger.Printf("Cart %s (%s - %s) is not in MusicOne, nothing to move", info.CartID, artist, title)
		return nil
	}
	if err != nil {
		return fmt.Errorf("MusicOne category move failed for cart %s: %w", info.CartID, err)
	}

	if len(moves) == 0 {
		logger.Printf("MusicOne reported no stations holding cart %s", info.CartID)
		return nil
	}

	var problems []string
	for _, m := range moves {
		switch m.Result {
		case "moved":
			logger.Printf("Station %d: cart %s moved to '%s'", m.StationID, info.CartID, newCategory)
		case "unchanged":
			logger.Printf("Station %d: cart %s already in '%s'", m.StationID, info.CartID, newCategory)
		case "category_not_found":
			problems = append(problems, fmt.Sprintf("station %d has no category named '%s' (check category_mapping)", m.StationID, newCategory))
		case "error":
			problems = append(problems, fmt.Sprintf("station %d: %s", m.StationID, m.Message))
		default:
			problems = append(problems, fmt.Sprintf("station %d: unexpected result '%s'", m.StationID, m.Result))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("cart %s not moved everywhere: %s", info.CartID, strings.Join(problems, "; "))
	}
	return nil
}

// lookupCategory finds the mapping for a category name, ignoring case and
// surrounding spaces the way MusicOne matches category names.
func lookupCategory(categoryMap map[string]string, current string) (string, bool) {
	if v, ok := categoryMap[current]; ok {
		return v, true
	}
	want := strings.TrimSpace(current)
	for k, v := range categoryMap {
		if strings.EqualFold(strings.TrimSpace(k), want) {
			return v, true
		}
	}
	return "", false
}
