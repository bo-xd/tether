---
name: ai-control
description: Control the local Linux/Hyprland laptop, Wayland GUI, clipboard, terminal, and Chrome CDP via the zero-dependency ai-control MCP server or CLI.
---

# ai-control

Zero-dependency Go binary (`/home/bo/Coding/AI-control/bin/ai-control`) for autonomous Linux/Hyprland/Wayland/Chrome control.

## MCP Setup (Claude Code, Codex CLI, Antigravity `agy`, DeepSeek)

```json
{
  "mcpServers": {
    "ai-control": {
      "command": "/home/bo/Coding/AI-control/bin/ai-control",
      "args": ["mcp"]
    }
  }
}
```

## Core MCP Tools & CLI Equivalents

| Domain | MCP Tools | CLI |
|---|---|---|
| Shell | `exec` (`command`, `args`, `shell`, `dir`, `timeout_ms`, `full_output`) | `ai-control run [--shell] [--cwd dir] [--full-output] <cmd...>` |
| Hyprland | `hypr_workspaces`, `hypr_clients`, `hypr_activewindow`, `hypr_monitors`, `hypr_dispatch` (`verbose`) | `ai-control hypr [--verbose] <workspaces\|clients\|activewindow\|monitors\|dispatch ...>` |
| Screen | `screen_capture` (`active_window`, `region`, `format`, `quality`, `scale`, `output_path`) | `ai-control screen [--active-window] [--region "x,y wxh"] [--scale 0.5] [--output out.jpg]` |
| Input | `input_type`, `input_key`, `input_move`, `input_click`, `input_click_at`, `input_scroll`, `input_sequence` | `ai-control input [--dry-run] <type\|key\|move\|move-abs\|click\|click-at\|scroll>` |
| Clipboard | `clipboard_get`, `clipboard_set` | `wl-paste` / `wl-copy` |
| Chrome CDP | `cdp_targets`, `cdp_navigate`, `cdp_eval`, `cdp_dom_summary`, `cdp_screenshot` | `ai-control cdp [--port 9222] <targets\|navigate\|eval\|dom-summary\|screenshot>` |
| Tray Daemon | — | `ai-control tray` (D-Bus SNI + local settings WebUI + `$XDG_RUNTIME_DIR/ai-control.sock`) |

Notes:
- `hypr_dispatch`: Accepts Hyprland 0.56.2 Lua expressions (`hl.dsp.focus({ workspace = 2 })`) or translates legacy dispatchers (`exec`, `workspace`, `killactive`, `fullscreen`, `togglefloating`, `movetoworkspace`, `cyclenext`).
- `screen_capture` & `cdp_screenshot`: Default to JPEG `quality: 60` to minimize tokens; pass `scale: 0.5` for smaller images.
- `cdp_dom_summary`: Prefer over `cdp_screenshot` for web pages (returns visible links/buttons/inputs with selectors).

## Autonomous GUI Loop

1. Inspect state: `hypr_activewindow` / `hypr_clients`, or `screen_capture` (`active_window: true`, `scale: 0.5`).
2. Act: Use `input_click_at` (`x`, `y`, `screen_w`, `screen_h`) or `input_sequence` (`move_abs`, `click_at`, `type`, `key`, `sleep_ms`).
3. Verify: Re-check `hypr_activewindow`, `screen_capture`, or `clipboard_get`.

## Policy & Safety

- Config: `~/.config/ai-control/config.json` (hot-reloaded via mtime, `SIGHUP`, or tray WebUI).
- Controls: `paused` (blocks all), `read_only` (allows queries & `screen_capture`/`clipboard_get`; blocks `exec`, `hypr_dispatch`, `input_*`, `clipboard_set`, mutating CDP), per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`).
- Denylists: `exec_deny_patterns`, `path_deny_patterns`, `window_deny_patterns`, `cdp_deny_patterns` block sensitive windows (password managers, banking) and dangerous commands.
