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
| A11y Tree | `a11y_tree` (`app`, `role`, `text`, `max_depth`, `max_items`) | `tether a11y [--app substr] [--role substr] [--text substr] [--max-depth 12] [--max-items 80]` |
| Input | `input_type`, `input_key`, `input_move`, `input_click`, `input_click_at`, `input_scroll`, `input_sequence` | `tether input [--dry-run] [--active-window] [--expect-window substr] <type\|key\|move\|move-abs\|click\|click-at\|scroll\|sequence>` |
| Clipboard | `clipboard_get`, `clipboard_set` | `wl-paste` / `wl-copy` |
| Chrome CDP | `cdp_targets`, `cdp_navigate`, `cdp_eval`, `cdp_dom_summary`, `cdp_screenshot` | `tether cdp [--port 9222] <targets\|navigate\|eval\|dom-summary\|screenshot>` |
| Tray Daemon | — | `tether tray` (D-Bus SNI + local settings WebUI + `$XDG_RUNTIME_DIR/tether.sock`) |

Notes:
- `hypr_dispatch`: Accepts Hyprland 0.56.2 Lua expressions (`hl.dsp.focus({ workspace = 2 })`) or translates legacy dispatchers (`exec`, `workspace`, `focuswindow`, `focusmonitor`, `focuscurrentorlast`, `focusurgentorlast`, `movefocus`, `swapwindow`, `moveactive`, `resizeactive`, `killactive`, `fullscreen`, `togglefloating`, `movetoworkspace`, `cyclenext`).
- `input_click_at` / `move-abs`: Omit `screen_w`/`screen_h` (or pass `0`) to auto-resolve the multi-monitor desktop bounding box from `hypr_monitors`. Pass `--active-window` / `active_window: true` to interpret `(x, y)` relative to the focused window's `at` origin. Pointer moves follow a cubic deceleration curve; typing uses human-paced cadence with a `wl-copy` + `ctrl+v` fallback for non-ASCII characters. `expect_window` is enforced per step inside `input_sequence`.
- `cdp_*`: `target_id` is optional and defaults to the first active `page` target (or matches by URL/title substring).
- `screen_capture` & `cdp_screenshot`: Default to JPEG `quality: 60` to minimize tokens; pass `scale: 0.5` for smaller images.
- `cdp_dom_summary`: Prefer over `cdp_screenshot` for web pages (returns visible links/buttons/inputs with selectors, viewport `(x, y, w, h)` coordinates, and `chrome_top`).
- `a11y_tree` / `tether a11y`: Query AT-SPI2 over D-Bus for native/browser UI elements with exact `(cx, cy)` screen coordinates without needing CDP or screenshots.

## Autonomous GUI Loop

1. **Ground once**: Check `hypr_activewindow` / `hypr_clients`. If CDP is open, use `cdp_dom_summary`; otherwise take **1** `screen_capture` (`active_window: true`, `scale: 0.5`) to read all coordinates on the current screen.
2. **Batch same-screen actions**: Execute all clicks/typing on that screen together (`input_sequence` or `&&`-chained `tether input` calls), always passing `--expect-window <substr>` / `expect_window` so `tether` aborts immediately if focus changes. Do **not** re-screenshot between fields on the same view.
3. **Verify once**: Take **1** `screen_capture` (or check `hypr_activewindow` / `clipboard_get`) after submitting, navigating, or when the UI layout changes.

## Real Browser Workflow (Portable)

- Prefer the user's real, logged-in browser over a fresh isolated profile (`--user-data-dir=/tmp/...`), unless the user asks for an isolated session.
- Never hardcode browser binary names or launcher keybinds:
  1. Check `cdp_targets` first; if CDP is active on their running browser, use `cdp_*` directly.
  2. Otherwise, check `hypr_clients` for an existing browser window and focus it (`hypr_dispatch focuswindow address:<addr>`), or open URLs via the system default handler (`hypr_dispatch exec "xdg-open <url>"`) and drive it with `screen_capture` + `input_*`.

## Policy & Safety

- Config: `~/.config/tether/config.json` (hot-reloaded via mtime, `SIGHUP`, or tray WebUI).
- Controls: `paused` (blocks all), `read_only` (allows queries & `screen_capture`/`clipboard_get`; blocks `exec`, `hypr_dispatch`, `input_*`, `clipboard_set`, mutating CDP), per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`), `allow_concurrent` (runs screen capture, keyboard typing, and mouse movement on separate concurrent lanes), and `input_speed` (`0.25`–`10.0` multiplier for typing/mouse cadence).
- Denylists: `exec_deny_patterns`, `path_deny_patterns`, `window_deny_patterns`, `cdp_deny_patterns` block sensitive windows (password managers, banking) and dangerous commands.
