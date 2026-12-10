# Now Playing Slack Bot

A Windows service that monitors a text file for changes and posts updates to Slack. Built with Go for easy single-executable deployment.

## Features

- Monitors a text file for changes in real-time
- Posts "Now playing: {content}" messages to a specified Slack channel
- Listens for reactions (thumbs up/down) on posted messages via Socket Mode
- On 👍/👎, moves the song to another category in MusicOne Cloud (via the Sync API)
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

2. **MusicOne Cloud API key**: MusicOne → Preferences → Automation Software (one key per organisation).

3. **PlayoutONE database access**: the [Microsoft ODBC Driver 18 for SQL Server](https://learn.microsoft.com/sql/connect/odbc/download-odbc-driver-for-sql-server) on the machine running the bot, and a SQL login that can read `PlayoutONE_Standard`.

4. **Go** (for building from source):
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

See `config.json.example`. Beyond the Slack and file settings:

| Key | Purpose |
|-----|---------|
| `musicone.api_key` | MusicOne organisation API key |
| `musicone.base_url` | Your region's API server. US accounts: `https://us.api.musicone.io`. Defaults to `https://api.musicone.io` (EU) |
| `playoutone.connection_string` | ODBC connection string for PlayoutONE's SQL Server (`<host>\\p1sqlexpress`, database `PlayoutONE_Standard`) |
| `playoutone.lookup_query` | Optional override for the cart lookup (see below) |
| `category_mapping.on_downvote` / `on_upvote` | Current category name → new category name, using your real MusicOne category names (matched ignoring case and surrounding spaces) |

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
4. When users add 👍 or 👎 reactions to the bot's messages, the song's category is updated in MusicOne Cloud (see below)

## Reaction Handling

When someone adds 👍 or 👎 to a "Now playing" message:

1. The song is parsed from the message as `Artist - Title`.
2. The bot looks the song up in PlayoutONE's database to get its cart ID (`Audio.UID`) and current category name (`Category.Category`).
3. The current category is run through `category_mapping` (`on_upvote` or `on_downvote`). If it isn't in the map, nothing happens.
4. The song is moved in MusicOne Cloud with `POST /sync/media/category` (`{"cartId": …, "category": …}`), on every station that has it. The log shows each station's result (`moved`, `unchanged`, `category_not_found`, `error`).

Temporary MusicOne failures (network errors, 5xx, `station_restoring`, `station_import_in_progress`) are retried with backoff (30s, 1m, 2m, 4m). The move never creates categories or songs: a category name a station doesn't have, or a cart MusicOne doesn't know, is logged and left alone.

For the move to reach PlayoutONE (so later lookups see the new category), turn it on in CloudSync: under **PlayoutONE station mapping**, select the PlayoutONE station and tick the box next to it.

Notes:
- The legacy Music 1 version also reset rank and play credits in `CatItems`. MusicOne Cloud manages that itself; the Sync API has no fields for it.
- The default lookup query is:

  ```sql
  SELECT TOP 1 a.UID, c.Category
  FROM Audio a LEFT JOIN Category c ON a.Category = c.ID
  WHERE a.Title = ? AND a.Artist = ?
  ORDER BY a.ID DESC
  ```

  Set `playoutone.lookup_query` to override it. It must take `title, artist` and return `cart ID, category name`.

The legacy Music 1 (Access `.mdb`) implementation lives on the `music1` branch.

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
