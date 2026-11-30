---
name: tether
description: Control the local Linux/Hyprland laptop, Wayland GUI, clipboard, terminal, and Chrome CDP via the zero-dependency tether MCP server or CLI.
---

# tether

Zero-dependency Go binary (`/home/bo/Coding/tether/bin/tether`) for autonomous Linux/Hyprland/Wayland/Chrome control.

## MCP Setup (Claude Code, Codex CLI, Antigravity `agy`, DeepSeek)

```json
{
  "mcpServers": {
    "tether": {
      "command": "/home/bo/Coding/tether/bin/tether",
      "args": ["mcp"]
    }
  }
}
```

## Core MCP Tools & CLI Equivalents

| Domain | MCP Tools | CLI |
|---|---|---|
| Shell | `exec` (`command`, `args`, `shell`, `dir`, `timeout_ms`, `full_output`) | `tether run [--shell] [--cwd dir] [--full-output] <cmd...>` |
| Hyprland | `hypr_workspaces`, `hypr_clients`, `hypr_activewindow`, `hypr_monitors`, `hypr_dispatch` (`verbose`) | `tether hypr [--verbose] <workspaces\|clients\|activewindow\|monitors\|dispatch ...>` |
| Screen | `screen_capture` (`active_window`, `region`, `format`, `quality`, `scale`, `output_path`) | `tether screen [--active-window] [--region "x,y wxh"] [--scale 0.5] [--output out.jpg]` |
| Input | `input_type`, `input_key`, `input_move`, `input_click`, `input_click_at`, `input_scroll`, `input_sequence` | `tether input [--dry-run] <type\|key\|move\|move-abs\|click\|click-at\|scroll>` |
| Clipboard | `clipboard_get`, `clipboard_set` | `wl-paste` / `wl-copy` |
| Chrome CDP | `cdp_targets`, `cdp_navigate`, `cdp_eval`, `cdp_dom_summary`, `cdp_screenshot` | `tether cdp [--port 9222] <targets\|navigate\|eval\|dom-summary\|screenshot>` |
| Tray Daemon | — | `tether tray` (D-Bus SNI + local settings WebUI + `$XDG_RUNTIME_DIR/tether.sock`) |

Notes:
- `hypr_dispatch`: Accepts Hyprland 0.56.2 Lua expressions (`hl.dsp.focus({ workspace = 2 })`) or translates legacy dispatchers (`exec`, `workspace`, `focuswindow`, `killactive`, `fullscreen`, `togglefloating`, `movetoworkspace`, `cyclenext`).
- `input_click_at` / `move-abs`: Omit `screen_w`/`screen_h` (or pass `0`) to auto-resolve the multi-monitor desktop bounding box from `hypr_monitors`. Pointer moves follow a cubic deceleration curve; typing uses human-paced cadence with a `wl-copy` + `ctrl+v` fallback for non-ASCII characters.
- `cdp_*`: `target_id` is optional and defaults to the first active `page` target (or matches by URL/title substring).
- `screen_capture` & `cdp_screenshot`: Default to JPEG `quality: 60` to minimize tokens; pass `scale: 0.5` for smaller images.
- `cdp_dom_summary`: Prefer over `cdp_screenshot` for web pages (returns visible links/buttons/inputs with selectors).

## Autonomous GUI Loop

1. Inspect state: `hypr_activewindow` / `hypr_clients`, or `screen_capture` (`active_window: true`, `scale: 0.5`).
2. Verify focus before input: Confirm `hypr_activewindow` is the intended window on the expected monitor, and pass `--expect-window <substr>` (CLI) or `expect_window` (MCP) so `tether` aborts automatically if focus changes or the window isn't present.
3. Act one step at a time: Never chain blind multi-step `click-at` / `type` shell scripts without re-checking `hypr_activewindow` or `screen_capture` between steps.
4. Verify: Re-check `hypr_activewindow`, `screen_capture`, or `clipboard_get`.

## Real Browser Workflow (Portable)

- Prefer the user's real, logged-in browser over a fresh isolated profile (`--user-data-dir=/tmp/...`), unless the user asks for an isolated session.
- Never hardcode browser binary names or launcher keybinds:
  1. Check `cdp_targets` first; if CDP is active on their running browser, use `cdp_*` directly.
  2. Otherwise, check `hypr_clients` for an existing browser window and focus it (`hypr_dispatch focuswindow address:<addr>`), or open URLs via the system default handler (`hypr_dispatch exec "xdg-open <url>"`) and drive it with `screen_capture` + `input_*`.

## Policy & Safety

- Config: `~/.config/tether/config.json` (hot-reloaded via mtime, `SIGHUP`, or tray WebUI).
- Controls: `paused` (blocks all), `read_only` (allows queries & `screen_capture`/`clipboard_get`; blocks `exec`, `hypr_dispatch`, `input_*`, `clipboard_set`, mutating CDP), per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`).
- Denylists: `exec_deny_patterns`, `path_deny_patterns`, `window_deny_patterns`, `cdp_deny_patterns` block sensitive windows (password managers, banking) and dangerous commands.
