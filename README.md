# ai-control

Zero-dependency Go stdlib laptop control CLI, stdio MCP server, and native D-Bus system tray for Linux/Hyprland.

Built with `CGO_ENABLED=0` using only the Go standard library and native OS/kernel interfaces (POSIX subprocesses, Hyprland Unix sockets, `/dev/uinput` ioctls, D-Bus session socket, and raw RFC 6455 WebSocket for Chrome DevTools Protocol).

## Features

- `run` — Execute commands or shell snippets with timeout, working directory, JSON output, and head+tail truncation (`--full-output` to disable).
- `hypr` — Hyprland IPC (`workspaces`, `clients`, `activewindow`, `monitors`, `dispatch`, `--verbose` for full fields; supports Hyprland 0.56.2 dispatch syntax).
- `input` — Virtual keyboard/mouse via `/dev/uinput` (`type`, `key`, `move`, `click`, `scroll`, `--dry-run`).
- `cdp` — Chrome DevTools Protocol over raw WebSocket (`version`, `targets`, `navigate`, `eval`, `dom-summary`, `screenshot`, `--verbose`).
- `mcp` — Policy-enforced stdio JSON-RPC 2.0 MCP server exposing `exec`, `hypr_*`, `input_*` (including batched `input_sequence`), and `cdp_*` tools.
- `tray` — Native D-Bus (`StatusNotifierItem` + `com.canonical.dbusmenu`) system tray, localhost settings WebUI, and `$XDG_RUNTIME_DIR/ai-control.sock` control daemon.

## Policy & Configuration

Runtime permissions and exclusions are stored in `~/.config/ai-control/config.json` (auto-created with safe defaults if missing) and can also be toggled from the `tray` menu or its local WebUI:

- Master pause (`paused`) and `read_only` mode
- Per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`)
- Exclusion lists for denied Hyprland window classes/titles, filesystem paths, shell commands, and CDP domains
- Output truncation limits (`max_output_bytes`, `max_output_lines`)

## Build & Test

```sh
make build   # builds static binary at bin/ai-control
make test    # runs CGO_ENABLED=0 go test -v ./...
make vet     # runs CGO_ENABLED=0 go vet ./...
```

Or directly with Go:

```sh
go test ./...
```

## Usage Examples

```sh
# Run a command (compact output by default, --full-output for untruncated)
./bin/ai-control run -- echo "hello"
./bin/ai-control run --timeout 10s --full-output --shell "uname -a"

# Hyprland IPC (compact JSON by default, --verbose for full fields)
./bin/ai-control hypr monitors
./bin/ai-control hypr --verbose clients
./bin/ai-control hypr dispatch exec "true"

# Virtual input (dry-run)
./bin/ai-control input --dry-run type "hello"
./bin/ai-control input --dry-run key "ctrl+c"

# Chrome DevTools Protocol (requires Chrome with --remote-debugging-port=9222)
./bin/ai-control cdp --port 9222 version
./bin/ai-control cdp --port 9222 targets
./bin/ai-control cdp --port 9222 dom-summary

# Start stdio MCP server or system tray daemon
./bin/ai-control mcp
./bin/ai-control tray
```
