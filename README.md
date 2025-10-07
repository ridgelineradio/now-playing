# Now Playing Slack Bot

A Windows service that monitors a text file for changes and posts updates to Slack. Built with Go for easy single-executable deployment.

## Features

- Monitors a text file for changes in real-time
- Posts "Now playing: {content}" messages to a specified Slack channel
- Listens for reactions (thumbs up/down) on posted messages via Socket Mode
- Runs as a Windows service
- JSON-based configuration (no environment variables)
- Logs errors to a local file

## Prerequisites

1. **Slack App Setup**:
   - Create a new Slack App at https://api.slack.com/apps
   - Enable Socket Mode in your app settings
   - Generate an App-Level Token with `connections:write` scope (starts with `xapp-`)
   - Add Bot Token Scopes:
     - `chat:write` - Post messages
     - `reactions:read` - Read reactions on messages
     - `channels:history` - Read message content when reactions are added
   - Install the app to your workspace
   - Copy the Bot User OAuth Token (starts with `xoxb-`)
   - Subscribe to bot events:
     - `reaction_added`
     - `reaction_removed`

2. **Go** (for building from source):
   - Go 1.19 or later

## Installation

### Building

On a Windows machine:

```bash
go mod download
go build -o now-playing.exe
```

For cross-compilation from macOS/Linux:

```bash
GOOS=windows GOARCH=amd64 go build -o now-playing.exe
```

### Configuration

1. Copy `config.json.example` to `config.json` in the same directory as `now-playing.exe`
2. Edit `config.json` with your settings:

```json
{
  "slack_bot_token": "xoxb-your-bot-token-here",
  "slack_app_token": "xapp-your-app-token-here",
  "channel_id": "C1234567890",
  "file_path": "C:\\path\\to\\nowplaying.txt",
  "log_file": "now-playing.log"
}
```

**Finding your Channel ID**:
- Right-click on the channel in Slack → View channel details
- Scroll down to find the Channel ID

### Installing as Windows Service

Open PowerShell or Command Prompt **as Administrator**:

```powershell
# Navigate to the directory containing now-playing.exe
cd C:\path\to\now-playing

# Install the service
.\now-playing.exe -service install

# Start the service
.\now-playing.exe -service start
```

### Service Management

```powershell
# Check service status (via Windows Services)
services.msc

# Stop the service
.\now-playing.exe -service stop

# Start the service
.\now-playing.exe -service start

# Uninstall the service
.\now-playing.exe -service uninstall
```

Alternatively, use Windows Services Manager (`services.msc`) and look for "Now Playing Slack Bot".

## Running Without Service (for testing)

Simply run the executable directly:

```powershell
.\now-playing.exe
```

Press `Ctrl+C` to stop.

## How It Works

1. The bot monitors the specified file for changes using filesystem notifications
2. When the file content changes, it posts a message to Slack: "Now playing: {content}"
3. The bot maintains a Socket Mode connection to receive reaction events
4. When users add 👍 or 👎 reactions to the bot's messages, events are logged (ready for custom handling)

## Reaction Handling

The bot currently logs thumbs up and thumbs down reactions. To add custom logic:

Edit `main.go` in the `handleReaction` function (lines 232-238):

```go
case "+1", "thumbsup":
    logger.Printf("Thumbs up received - handler placeholder")
    // Add your custom logic here

case "-1", "thumbsdown":
    logger.Printf("Thumbs down received - handler placeholder")
    // Add your custom logic here
```

## Logging

Logs are written to the file specified in `config.json` (default: `now-playing.log`) in the same directory as the executable.

To view logs:
```powershell
Get-Content .\now-playing.log -Tail 50 -Wait
```

## Troubleshooting

**Service won't start**:
- Check `now-playing.log` for errors
- Verify `config.json` is in the same directory as `now-playing.exe`
- Ensure Slack tokens are valid
- Verify the file path exists or the parent directory is accessible

**File changes not detected**:
- Ensure the file path in config.json uses double backslashes: `C:\\path\\to\\file.txt`
- Verify the bot has read permissions for the file
- Check the log file for watcher errors

**Messages not posting to Slack**:
- Verify the bot is invited to the channel
- Check that the channel_id is correct
- Ensure the bot token has `chat:write` scope
- Review logs for Slack API errors

**Reactions not detected**:
- Verify Socket Mode is enabled in your Slack app
- Check that the app token has `connections:write` scope
- Ensure event subscriptions include `reaction_added` and `reaction_removed`
- The bot only responds to reactions on its own messages

## License

MIT
