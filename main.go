package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/alexbrainman/odbc"
	"github.com/fsnotify/fsnotify"
	"github.com/kardianos/service"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

type Config struct {
	SlackBotToken   string          `json:"slack_bot_token"`
	SlackAppToken   string          `json:"slack_app_token"`
	ChannelID       string          `json:"channel_id"`
	FilePath        string          `json:"file_path"`
	LogFile         string          `json:"log_file"`
	DatabasePath    string          `json:"database_path"`
	CategoryMapping CategoryMapping `json:"category_mapping"`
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

var (
	config        Config
	logger        *log.Logger
	lastContent   string
	lastMessageTS string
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
	// Load configuration
	if err := loadConfig(); err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Setup logging
	if err := setupLogging(); err != nil {
		return fmt.Errorf("failed to setup logging: %w", err)
	}

	logger.Println("Starting Now Playing bot...")

	p.exit = make(chan struct{})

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
	close(p.exit)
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
		return fmt.Errorf("failed to parse config: %w", err)
	}

	return nil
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
		if err := updateSongCategory(song, config.CategoryMapping.OnUpvote); err != nil {
			logger.Printf("Failed to update category for upvote: %v", err)
		}
	case "-1", "thumbsdown":
		logger.Printf("Thumbs down for: %s", song)
		if err := updateSongCategory(song, config.CategoryMapping.OnDownvote); err != nil {
			logger.Printf("Failed to update category for downvote: %v", err)
		}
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

func updateSongCategory(song string, categoryMap map[string]string) error {
	artist, title, err := parseSongInfo(song)
	if err != nil {
		return fmt.Errorf("failed to parse song info: %w", err)
	}

	logger.Printf("Updating category for artist='%s', title='%s'", artist, title)

	// Open ODBC connection with minimal-change parameters
	connStr := fmt.Sprintf("Driver={Microsoft Access Driver (*.mdb, *.accdb)};DBQ=%s;", config.DatabasePath)
	db, err := sql.Open("odbc", connStr)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()

	// Find the song by joining Songs and Artists tables
	query := `
		SELECT Songs.ID, Songs.Category
		FROM Songs
		INNER JOIN Artists ON Songs.Artist = Artists.ID
		WHERE Songs.Title = ? AND Artists.Name = ?
	`

	rows, err := db.Query(query, title, artist)
	if err != nil {
		return fmt.Errorf("failed to execute query: %w", err)
	}
	defer rows.Close()

	// Check if song was found
	if !rows.Next() {
		logger.Printf("Song not found in database: %s - %s", artist, title)
		return nil
	}

	// Get current category
	var songID int
	var currentCategory string
	err = rows.Scan(&songID, &currentCategory)
	if err != nil {
		return fmt.Errorf("failed to scan row: %w", err)
	}
	rows.Close()

	logger.Printf("Song ID: %d, Current category: %s", songID, currentCategory)

	// Check if current category is in the mapping
	newCategory, exists := categoryMap[currentCategory]
	if !exists {
		logger.Printf("Current category '%s' not in mapping, skipping update", currentCategory)
		return nil
	}

	logger.Printf("Updating category from '%s' to '%s'", currentCategory, newCategory)

	// Get the new rank for the target category
	var maxRank sql.NullInt64
	err = db.QueryRow("SELECT MAX(Rank) FROM CatItems WHERE Category = ?", newCategory).Scan(&maxRank)
	if err != nil {
		return fmt.Errorf("failed to get max rank: %w", err)
	}

	newRank := 1
	if maxRank.Valid {
		newRank = int(maxRank.Int64) + 1
	}
	logger.Printf("New rank will be: %d", newRank)

	// Update the Songs table
	result, err := db.Exec("UPDATE Songs SET Category = ? WHERE ID = ?", newCategory, songID)
	if err != nil {
		return fmt.Errorf("failed to update Songs table: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	logger.Printf("Songs table: %d row(s) updated", rowsAffected)

	// Update the CatItems table
	result, err = db.Exec(`
		UPDATE CatItems
		SET Category = ?, Rank = ?, PlayCredits = 0, LastPlayId = 0
		WHERE Song = ?
	`, newCategory, newRank, songID)
	if err != nil {
		return fmt.Errorf("failed to update CatItems table: %w", err)
	}
	rowsAffected, _ = result.RowsAffected()
	logger.Printf("CatItems table: %d row(s) updated", rowsAffected)

	logger.Printf("Successfully updated category to '%s' with rank %d", newCategory, newRank)
	return nil
}
