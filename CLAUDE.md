# CLAUDE.md

This file provides guidance to Claude Code when working with this repository. For full installation and setup instructions, see **README.md**.

## Project Overview

WhatsApp MCP server that enables AI assistants to interact with WhatsApp. Two components:

1. **Go WhatsApp Bridge** (`whatsapp-bridge/`): Connects to WhatsApp Web API via `whatsmeow`, maintains SQLite database, exposes HTTP API on port 8080
2. **Python MCP Server** (`whatsapp-mcp-server/`): Implements MCP protocol using FastMCP, provides WhatsApp tools to AI clients

### Data Flow
```
MCP Client (Claude/Cursor) → Python MCP Server (stdio) → Go HTTP API (:8080) → WhatsApp Web API
                                        ↕ shared data folder ↕
                              messages.db + whatsapp.db + media files
```

Both components share a **data folder** (configured via `-storage-path` for Go and `--attachments-path` for Python). This folder contains `messages.db`, `whatsapp.db`, and downloaded media organized by chat JID.

## Development Commands

### Go WhatsApp Bridge
```bash
cd whatsapp-bridge
go build -o whatsapp-bridge main.go          # Build
./whatsapp-bridge -storage-path="$HOME/CLAUDE/whatsapp-media"  # Run
```

> ⚠️ **macOS + launchd: never let the launchd plist point at a binary inside `~/Downloads`, `~/Desktop` or `~/Documents`.** After a rebuild, a binary in those TCC-protected folders hangs forever in `dyld` (`open()` of its own binary) when started by launchd - process alive, no stdout, never binds `:8080`. It runs fine from a terminal, which makes it confusing. See README.md → "macOS gotcha".

### Deployments (two machines, different layouts)

| | MacBook Pro (`cristi`) | Mac mini (`ks1`, server) |
|---|---|---|
| Runtime binary | `~/CLAUDE/whatsapp-bridge/whatsapp-bridge` | `~/.local/bin/whatsapp-bridge` |
| Data (`whatsapp.db`, `messages.db`, media) | `~/CLAUDE/whatsapp-media/` | `~/.local/share/whatsapp/` (chmod 700) |
| launchd | LaunchAgent `~/Library/LaunchAgents/com.kilostop.whatsapp-bridge.plist` (`gui/$(id -u)`) | **system LaunchDaemon** `/Library/LaunchDaemons/com.kilostop.whatsapp-bridge.plist`, `UserName ks1` - the mini has no GUI login, LaunchAgents never load there |
| WhatsApp device | `:61` | `:63` (separate linked device, own QR) |
| Restart | `launchctl kickstart -k gui/$(id -u)/com.kilostop.whatsapp-bridge` | `sudo launchctl kickstart -k system/com.kilostop.whatsapp-bridge` |
| REST auth | none (single-user machine) | `-token-file ~/.config/whatsapp-bridge/token` (since 2026-09-23); MCP gets `WHATSAPP_API_TOKEN_FILE` in `.mcp.json` |

**Colleague accounts on the mini** (since 2026-09-23): one bridge per macOS account, LaunchDaemon `com.kilostop.whatsapp-bridge.<Account>` running as that user, port `8080 + UID - 500`, always with `-token-file` (loopback is shared by all accounts, so an unauthenticated API lets any local user send as that account). Shared read-only install: `/usr/local/bin/whatsapp-bridge`, `/usr/local/share/whatsapp-mcp/`. Installer + details: MG_CP `WORKBENCH/20260923 WHATSAPP AGENT ELENA/install-whatsapp-coleg.sh`. Linking without QR: `connection(action="pair", phone=...)` returns an 8-character code typed on the phone.

After `go build` in the repo, `cp` the binary to the machine's runtime path before restarting launchd.

**One binary for both machines: build with `MACOSX_DEPLOYMENT_TARGET=26.0`.** The MacBook builds for its own macOS by default (`minos 27.2` on 2026-12-13), newer than the mini's (26.7). Check with `otool -l whatsapp-bridge | grep -A4 LC_BUILD_VERSION`.

```bash
cd whatsapp-bridge && MACOSX_DEPLOYMENT_TARGET=26.0 go build -trimpath -o whatsapp-bridge .
```

**Install over a running binary with `cp` to `<path>.new` + `mv`, never `cp` onto the path itself:** overwriting the file in place makes macOS kill the running process (`OS_REASON_CODESIGNING`). On the mini the colleagues' bridges are updated with `update-whatsapp-colegi.sh` (MG_CP, `OPERATIONAL/TEAM AGENTIC SETUP/WhatsApp pentru agenti.md`), which does this.

### Python MCP Server
```bash
cd whatsapp-mcp-server
uv sync                                      # Install/sync dependencies
uv run main.py --attachments-path="$HOME/CLAUDE/whatsapp-media"  # Run
```

## MCP Client Configuration (`.mcp.json`)

To use this MCP server in a project, create a `.mcp.json` file in the project root:

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/opt/homebrew/bin/uv",
      "args": [
        "run",
        "--directory",
        "/ABSOLUTE/PATH/TO/whatsapp-mcp/whatsapp-mcp-server",
        "main.py",
        "--attachments-path",
        "/ABSOLUTE/PATH/TO/WhatsApp-MCP-Data"
      ]
    }
  }
}
```

**Paths to replace:**
- `command`: result of `which uv`
- `--directory`: absolute path to the `whatsapp-mcp-server/` folder
- `--attachments-path`: same folder as the Go bridge's `-storage-path`

**Where to save:**
- **Claude Code**: `.mcp.json` in project root (already gitignored)
- **Claude Desktop**: add to `~/Library/Application Support/Claude/claude_desktop_config.json`
- **Cursor**: add to `~/.cursor/mcp.json`

## Architecture

### MCP Tools - Progressive Disclosure

The server uses **hybrid progressive disclosure**: 6 tools exposed directly, 8 hidden tool groups discoverable via meta-tools.

**5 direct tools** (always visible to the LLM):
- `connection` - check status or reconnect dropped session (actions: status, reconnect)
- `search_contacts` - search by name or phone
- `list_messages` - query messages with filters, pagination, context
- `list_chats` - list chats sorted by activity or name
- `send_message` - multi-action: text, file, audio, reply, broadcast

**2 meta-tools** (progressive disclosure):
- `search_tools(query)` - discover hidden tools by keyword
- `execute_tool(tool_name, params)` - run a hidden tool

**8 hidden tool groups** (via `search_tools` → `execute_tool`):
- `download_media` - download media files from messages
- `get_chat_info` - chat/contact lookup (5 actions)
- `message_action` - react, edit, delete, mark read, poll (5 actions)
- `manage_group` - create, join, leave, settings, participants (12 actions)
- `search_messages` - message context, cross-group search (2 actions)
- `analytics` - group activity, engagement, journey, overlap (4 actions)
- `manage_profile` - presence, about, status, registration check (4 actions)
- `manage_channel` - newsletters, communities, sub-groups (6 actions)

### Go HTTP API (`whatsapp-bridge/main.go`)

Single file. All endpoints under `/api/` prefix on port 8080. Key routes:
- `/api/status` - GET connection status (connected, logged_in)
- `/api/reconnect` - POST reconnect dropped session without restart
- `/api/send` - send text/media messages
- `/api/download` - download media from messages
- `/api/create_group`, `/api/join_group`, `/api/leave_group` - group lifecycle
- `/api/get_group_info`, `/api/get_group_invite_link` - group queries
- `/api/update_group_participants` - add/remove/promote/demote
- `/api/set_group_*` - group settings (name, topic, photo, announce, locked, join_approval)
- `/api/send_reaction`, `/api/edit_message`, `/api/delete_message`, `/api/mark_read`
- `/api/create_poll`, `/api/send_reply`
- `/api/send_presence`, `/api/set_status_message`, `/api/send_status`
- `/api/create_newsletter`, `/api/get_newsletters`, `/api/newsletter_send`
- `/api/link_group`, `/api/unlink_group`, `/api/get_sub_groups`
- `/api/is_on_whatsapp`, `/api/get_contact_groups`

### Python MCP Server (`whatsapp-mcp-server/`)

- **main.py**: MCP server - tool definitions, hidden tool registry, progressive disclosure logic
- **whatsapp.py**: Core WhatsApp functions (50+ functions), communicates with Go bridge HTTP API and reads directly from shared SQLite database
- **audio.py**: Audio conversion to `.ogg` Opus format (requires FFmpeg)

### Database Schema

**chats table**: `jid` (PK), `name`, `last_message_time`

**messages table**: `id` + `chat_jid` (composite PK), `sender`, `content`, `timestamp`, `is_from_me`, `media_type`, `filename`, `url`, `media_key`, `file_sha256`, `file_enc_sha256`, `file_length`

**Indexes**: `idx_messages_chat_timestamp` (chat_jid, timestamp), `idx_messages_sender` (sender), `idx_chats_name` (name)

**scheduled_pending / scheduled_keys** (since 2026-12-15, `whatsapp-bridge/scheduled.go`): scheduled messages arrive sealed (`conditionalRevealMessage`) and are opened with a key the server sends at the scheduled time. `scheduled_pending` keeps the sealed payload per message (`status`: `pending`, `revealed`, `unsupported`, `failed`, `not_posted`, `cancelled`); `scheduled_keys` keeps reveal keys by `reveal_key_id`; `scheduled_edits` keeps edits that arrived while their target was still sealed, applied right after the reveal. A revealed message is a normal row in `messages`, timestamped at the scheduled time. Agents never read these tables; they are for diagnosis.

### Scheduled messages, in short

- The sealed message comes as a normal `events.Message`; the key comes in `<notification type="mex"><update op_name="NotificationScheduledMessageReveal">`, which upstream whatsmeow drops. **The bridge builds against our fork** `cristip73/whatsmeow`, branch `scheduled-messages` (`replace` line in `whatsapp-bridge/go.mod`; local clone `~/CODE/whatsmeow`), which adds `events.ScheduledMessageReveal`, `events.ScheduledMessagePost`, the stanza key in `MsgMetaInfo` and `DecryptConditionalRevealMessage`. We did not open our own PR: upstream got **tulir/whatsmeow#1402** (16 Dec 2026, open) for the same thing, with other names. When it is merged, drop the `replace`, `go get` upstream and rename in `scheduled.go`: `evt.Chat` -> `evt.ChatJID`, `evt.ScheduledTime` -> `evt.ScheduledTimestamp`, `Info.MsgMetaInfo.Scheduled*` -> `Info.MsgMetaInfo.ScheduledMessage` (a pointer, nil when absent; fields `RevealKeyID`, `RevealKey`, `ScheduledTimestamp`), and `DecryptConditionalRevealMessage` takes the `*waE2E.ConditionalRevealMessage` itself, not the outer message. The test helper `deliver` decodes JSON into the event types, which only our fork supports: build the events directly there. Check the merged names first, review may change them.
- **Updating whatsmeow** = rebase the fork branch on `upstream/main` and push it, **tag the new head in the fork** (`bridge-YYYYMMDD`; a rebase orphans the old commits, and a tag is what keeps the one `go.mod` points at fetchable), then `go mod edit -replace go.mau.fi/whatsmeow=github.com/cristip73/whatsmeow@<commit>` and `go mod tidy`.
- Our own scheduled messages carry the key in the stanza (`<meta type="scheduled_message">`, exposed as `Info.MsgMetaInfo.ScheduledRevealKey`); they are stored only after `NotificationScheduledMessagePost` reports `SUCCESS`.
- The logger tap from the first version (`nodeTapLogger`) is still there, for diagnostics only: it names server notifications once per start and logs the shape (never the values) of scheduled-message stanzas (`raw mex ...`, `raw scheduled meta ...`). `node tap saw no stanzas` in the log now means only that these lines are off.
- `grep '\[scheduled\]'` in the bridge log shows every step.

## Important Notes

- Go bridge must be running before using MCP server
- First run requires QR code scan (WhatsApp -> Linked Devices -> Link a Device)
- Sessions expire ~20 days - re-scan QR code when that happens
- Dropped connections can be recovered via `connection(action="reconnect")` or `curl -X POST localhost:8080/api/reconnect` - no bridge restart needed
- `--attachments-path` (Python) and `-storage-path` (Go) must point to the **same folder**
- Media stored as metadata only; use `download_media` tool to fetch actual files
- Audio voice messages require `.ogg` Opus format; FFmpeg auto-converts other formats
- Windows requires CGO enabled and a C compiler (see README.md)
