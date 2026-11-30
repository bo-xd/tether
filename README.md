# ai-control

Zero-dependency Go stdlib laptop control CLI and stdio MCP server for Linux/Hyprland.

Built with `CGO_ENABLED=0` using only the Go standard library and native OS/kernel interfaces (POSIX subprocesses, Hyprland Unix sockets, `/dev/uinput` ioctls, and raw RFC 6455 WebSocket for Chrome DevTools Protocol).

## Features

- `run` — Execute commands or shell snippets with timeout, working directory, and JSON output.
- `hypr` — Hyprland IPC (`workspaces`, `clients`, `activewindow`, `monitors`, `dispatch`).
- `input` — Virtual keyboard/mouse via `/dev/uinput` (`type`, `key`, `move`, `click`, `scroll`, `--dry-run`).
- `cdp` — Chrome DevTools Protocol over raw WebSocket (`version`, `targets`, `navigate`, `eval`, `screenshot`).
- `mcp` — Stdio JSON-RPC 2.0 MCP server exposing `exec`, `hypr_*`, `input_*`, and `cdp_*` tools.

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
# Run a command
./bin/ai-control run -- echo "hello"
./bin/ai-control run --timeout 10s --shell "uname -a"

# Hyprland IPC
./bin/ai-control hypr monitors
./bin/ai-control hypr activewindow
./bin/ai-control hypr dispatch workspace 2

# Virtual input (dry-run)
./bin/ai-control input --dry-run type "hello"
./bin/ai-control input --dry-run key "ctrl+c"

# Chrome DevTools Protocol (requires Chrome with --remote-debugging-port=9222)
./bin/ai-control cdp --port 9222 version
./bin/ai-control cdp --port 9222 targets

# Start stdio MCP server
./bin/ai-control mcp
```
