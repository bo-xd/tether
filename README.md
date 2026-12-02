# tether

**Give AI agents (and your own scripts) safe, policy-controlled autonomy over a Linux/Hyprland desktop — from a single static Go binary.**

`tether` lets an AI assistant or CLI user inspect and control a Linux/Hyprland laptop: run shell commands, manage windows and workspaces, read accessibility trees, capture screenshots, drive Chrome/Chromium in the background, and simulate keyboard/mouse input. It ships as a zero-dependency (`CGO_ENABLED=0`) Go standard-library binary with a built-in safety policy engine and a system tray so you can watch what the agent is doing and pause or restrict it at any time.

## Why tether?

- **One binary, no runtime bloat**: Built purely on the Go stdlib talking directly to OS/kernel interfaces (POSIX subprocesses, Hyprland IPC sockets, `/dev/uinput`, AT-SPI2 over D-Bus, raw WebSocket CDP, and D-Bus StatusNotifierItem).
- **Non-intrusive by design**: Prefers background-safe Chrome DevTools Protocol (`cdp_launch` with an isolated profile) and AT-SPI2 accessibility actions (`a11y`) before touching `/dev/uinput` or stealing window focus.
- **Human-in-the-loop safety**: A hot-reloaded policy file (`~/.config/tether/config.json`) and a native system tray (`tether tray`) give you a master pause switch, read-only mode, per-subsystem toggles, and denylists for sensitive windows (password managers, banking), paths, domains, and shell commands.
- **Built for LLM efficiency**: Outputs compact JSON and head+tail truncated command logs by default, scales JPEG screenshots, and supports batched `input_sequence` + `wait_change` + `capture_after` in a single tool call.

## Ways to Use It

### 1. As an MCP Server (Claude Code, Codex CLI, Antigravity `agy`, etc.)

Add `tether` to your MCP client configuration:

```json
{
  "mcpServers": {
    "tether": {
      "command": "tether",
      "args": ["mcp"]
    }
  }
}
```

This exposes policy-enforced tools over stdio JSON-RPC 2.0: `exec`, `hypr_*`, `screen_capture`, `a11y_tree`/`a11y_act`, `input_*` (including batched `input_sequence`), `clipboard_get`/`clipboard_set`, and `cdp_*`.

### 2. As a Standalone Autonomous Agent

Run an in-process agent loop directly from your terminal against any OpenAI-compatible API (`TETHER_LLM_API_KEY` / `OPENAI_API_KEY` / `GEMINI_API_KEY`, `TETHER_LLM_BASE_URL`, `TETHER_LLM_MODEL`):

```sh
tether agent "open a terminal on workspace 2 and check disk usage"
```

### 3. With the System Tray & Live Controls

Run `tether tray` (or install the systemd user service) for a native D-Bus tray icon, a local SSE settings WebUI, a Wayland click-through cursor overlay, and the `$XDG_RUNTIME_DIR/tether.sock` control daemon.

### 4. Directly as a CLI

| Subcommand | What it does |
|---|---|
| `run` | Execute commands or shell snippets with timeout, working directory, JSON output, and head+tail truncation (`--full-output` to disable). |
| `hypr` | Query and control Hyprland (`workspaces`, `clients`, `activewindow`, `monitors`, `dispatch`; supports Hyprland 0.56.2 dispatch syntax). |
| `screen` | Capture the screen, a region, or the active window (`--active-window`, `--region`, `--scale`, `--wait-change`). |
| `a11y` | Query the AT-SPI2 accessibility tree over D-Bus (`--app`, `--role`, `--text`, `--max-depth`, `--max-items`). |
| `input` | Send virtual keyboard and mouse events via `/dev/uinput` (`type`, `key`, `move`, `move-abs`, `click`, `click-at`, `scroll`, `sequence`, `--expect-window`, `--dry-run`). |
| `cdp` | Automate Chrome/Chromium via Chrome DevTools Protocol (`version`, `targets`, `navigate`, `eval`, `dom-summary`, `screenshot`). |
| `mcp` | Start the policy-enforced stdio JSON-RPC 2.0 MCP server. |
| `agent` | Run the in-process autonomous agent loop for a goal. |
| `tray` | Start the system tray, local settings WebUI, cursor overlay, and control socket daemon. |

## Policy & Safety

Runtime permissions and exclusions live in `~/.config/tether/config.json` (auto-created with safe defaults on first run) and hot-reload on file change, `SIGHUP`, or via the `tray` menu and WebUI:

- **Global switches**: `paused` (blocks all actions) and `read_only` (allows queries, `screen_capture`, and `clipboard_get`; blocks mutations).
- **Per-subsystem toggles**: `allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`.
- **Denylists**: `window_deny_patterns`, `path_deny_patterns`, `exec_deny_patterns`, and `cdp_deny_patterns` to protect sensitive apps, files, commands, and sites.
- **Output & input tuning**: `max_output_bytes`, `max_output_lines`, `allow_concurrent`, and `input_speed`.

<details>
<summary><strong>Build, Install &amp; Test</strong></summary>

```sh
make build           # builds static binary at bin/tether
make install         # installs bin/tether to ~/.local/bin/tether
make install-service # installs contrib/tether-tray.service to ~/.config/systemd/user/
make test            # runs CGO_ENABLED=0 go test -v ./...
make vet             # runs CGO_ENABLED=0 go vet ./...
```

</details>

<details>
<summary><strong>CLI Examples</strong></summary>

```sh
# Run a command (compact output by default, --full-output for untruncated)
tether run -- echo "hello"
tether run --timeout 10s --full-output --shell "uname -a"

# Hyprland IPC (compact JSON by default, --verbose for full fields)
tether hypr monitors
tether hypr --verbose clients
tether hypr dispatch exec "true"

# Virtual input (dry-run)
tether input --dry-run type "hello"
tether input --dry-run key "ctrl+c"

# Screen & accessibility inspection
tether screen --active-window --scale 0.5 --output window.jpg
tether a11y --app firefox --role button

# Chrome DevTools Protocol (requires Chrome with --remote-debugging-port=9222)
tether cdp --port 9222 targets
tether cdp --port 9222 dom-summary
```

</details>
