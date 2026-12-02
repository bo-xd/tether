# tether

Zero-dependency Go stdlib laptop control CLI, stdio MCP server, and native D-Bus system tray for Linux/Hyprland.

Built with `CGO_ENABLED=0` using only the Go standard library and native OS/kernel interfaces (POSIX subprocesses, Hyprland Unix sockets, `/dev/uinput` ioctls, D-Bus session socket, and raw RFC 6455 WebSocket for Chrome DevTools Protocol).

## Features

- `run` — Execute commands or shell snippets with timeout, working directory, JSON output, and head+tail truncation (`--full-output` to disable).
- `hypr` — Hyprland IPC (`workspaces`, `clients`, `activewindow`, `monitors`, `dispatch`, `--verbose` for full fields; supports Hyprland 0.56.2 dispatch syntax).
- `input` — Virtual keyboard/mouse via `/dev/uinput` (`type`, `key`, `move`, `move-abs`, `click`, `click-at`, `scroll`, `sequence`, `--active-window`, `--expect-window`, `--dry-run`).
- `cdp` — Chrome DevTools Protocol over raw WebSocket (`version`, `targets`, `navigate`, `eval`, `dom-summary`, `screenshot`, `--verbose`).
- `a11y` — Query AT-SPI2 accessibility tree over D-Bus (`--app`, `--role`, `--text`, `--max-depth`, `--max-items`).
- `mcp` — Policy-enforced stdio JSON-RPC 2.0 MCP server exposing `exec`, `hypr_*`, `input_*` (including batched `input_sequence`, `capture_after`), `a11y_tree`/`a11y_act`, `screen_capture`, `clipboard_*`, and `cdp_*` (including pooled WebSockets, `cdp_launch`, `cdp_sequence`) tools.
- `agent` — Fast in-process autonomous agent loop (`tether agent "<goal>"`) with rolling observation pruning against any OpenAI-compatible API (`TETHER_LLM_API_KEY` / `OPENAI_API_KEY` / `GEMINI_API_KEY`, `TETHER_LLM_BASE_URL`, `TETHER_LLM_MODEL`).
- `tray` — Native D-Bus (`StatusNotifierItem` + `com.canonical.dbusmenu`) system tray, live SSE settings WebUI, Wayland click-through cursor overlay, and `$XDG_RUNTIME_DIR/tether.sock` control daemon.

## Policy & Configuration

Runtime permissions and exclusions are stored in `~/.config/tether/config.json` (auto-created with safe defaults if missing) and can also be toggled from the `tray` menu or its local WebUI:

- Master pause (`paused`) and `read_only` mode
- Per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`)
- Exclusion lists for denied Hyprland window classes/titles, filesystem paths, shell commands, and CDP domains
- Output truncation limits (`max_output_bytes`, `max_output_lines`)

## Build & Test

```sh
make build           # builds static binary at bin/tether
make test            # runs CGO_ENABLED=0 go test -v ./...
make vet             # runs CGO_ENABLED=0 go vet ./...
make install         # installs bin/tether to ~/.local/bin/tether
make install-service # installs contrib/tether-tray.service to ~/.config/systemd/user/
```

Or directly with Go:

```sh
go test ./...
```

## Usage Examples

```sh
# Run a command (compact output by default, --full-output for untruncated)
./bin/tether run -- echo "hello"
./bin/tether run --timeout 10s --full-output --shell "uname -a"

# Hyprland IPC (compact JSON by default, --verbose for full fields)
./bin/tether hypr monitors
./bin/tether hypr --verbose clients
./bin/tether hypr dispatch exec "true"

# Virtual input (dry-run)
./bin/tether input --dry-run type "hello"
./bin/tether input --dry-run key "ctrl+c"

# Chrome DevTools Protocol (requires Chrome with --remote-debugging-port=9222)
./bin/tether cdp --port 9222 version
./bin/tether cdp --port 9222 targets
./bin/tether cdp --port 9222 dom-summary

# Start stdio MCP server or system tray daemon
./bin/tether mcp
./bin/tether tray
```
