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
| Screen | `screen_capture` (`active_window`, `region`, `format`, `quality`, `scale`, `output_path`, `wait_change`, `change_timeout_ms`) | `tether screen [--active-window] [--region "x,y wxh"] [--scale 0.5] [--output out.jpg] [--wait-change]` |
| A11y Tree | `a11y_tree` (`app`, `role`, `text`, `max_depth`, `max_items`), `a11y_act` (`ref`, `action`) | `tether a11y [--app substr] [--role substr] [--text substr] [--max-depth 12] [--max-items 80]` |
| Input | `input_type`, `input_key`, `input_move`, `input_click`, `input_double_click`, `input_click_at`, `input_drag`, `input_scroll`, `input_sequence` | `tether input [--dry-run] [--active-window] [--expect-window substr] <type\|key\|move\|move-abs\|click\|click-at\|scroll\|sequence>` |
| Clipboard | `clipboard_get`, `clipboard_set` | `wl-paste` / `wl-copy` |
| Chrome CDP | `cdp_targets`, `cdp_navigate` (`wait_until`), `cdp_eval`, `cdp_dom_summary`, `cdp_click`, `cdp_type`, `cdp_press_key`, `cdp_scroll`, `cdp_wait`, `cdp_screenshot` | `tether cdp [--port 9222] <targets\|navigate\|eval\|dom-summary\|screenshot>` |
| Tray Daemon | — | `tether tray` (D-Bus SNI + local settings WebUI + `$XDG_RUNTIME_DIR/tether.sock`) |

Notes:
- `hypr_dispatch`: Accepts Hyprland 0.56.2 Lua expressions (`hl.dsp.focus({ workspace = 2 })`) or translates legacy dispatchers (`exec`, `workspace`, `focuswindow`, `focusmonitor`, `focuscurrentorlast`, `focusurgentorlast`, `movefocus`, `swapwindow`, `moveactive`, `resizeactive`, `killactive`, `fullscreen`, `togglefloating`, `movetoworkspace`, `cyclenext`).
- `input_click_at` / `move-abs`: Uses **global logical** coordinates by default. Omit `screen_w`/`screen_h` (or pass `0`) to auto-resolve the multi-monitor logical desktop bounding box from `hypr_monitors`. Pass `--active-window` / `active_window: true` only when `(x, y)` is relative to the focused window's `at` origin (do **not** combine `active_window: true` with global `a11y_tree` `(cx, cy)` coords). Pointer moves follow a cubic deceleration curve; typing uses human-paced cadence with a `wl-copy` + `ctrl+v` fallback for non-ASCII characters. `expect_window` is enforced per step inside `input_sequence`.
- `cdp_*`: `target_id` is optional and defaults to the first active `page` target (or matches by URL/title substring).
- `screen_capture` & `cdp_screenshot`: Default to JPEG `quality: 60` to minimize tokens; pass `scale: 0.5` for smaller images. `screen_capture` reports image `width`/`height` plus `logical_width`/`logical_height`, `origin_x`/`origin_y`, and `scale`. When clicking from a `screen_capture`, always convert to logical coordinates (multiply image `(x, y)` by `logical_width / width`, never pass raw `scale: 0.5` or HiDPI pixel coords to `input_click_at`).
- `cdp_dom_summary` & `cdp_click`: Prefer over `cdp_screenshot` for web pages (`cdp_dom_summary` returns visible links/buttons/inputs with `selector`, viewport `(x, y, w, h)` coordinates, and `chrome_top`). Use `cdp_click` with `selector` or viewport `(x, y)` to click web elements in 1 call (or add `chrome_top` if using `input_click_at` with `active_window: true`).
- `a11y_tree` / `tether a11y`: Query AT-SPI2 over D-Bus for native/browser UI elements with global logical `(cx, cy)` screen coordinates without needing CDP or screenshots.

## Autonomous GUI Loop

**Never open a new tab (`ctrl+t` / `xdg-open`) or type a URL when the target link/button is already visible on screen.** Click it directly:

1. **Ground once**: Check `hypr_activewindow` / `hypr_clients` and record the starting window's `address` (usually the user's terminal/CLI) before switching focus.
   - If CDP is available: use `cdp_dom_summary` + `cdp_click` (or `cdp_eval`).
   - Otherwise for native/browser UI: use `a11y_tree` (returns global logical `(cx, cy)`) + `input_click_at` (with `active_window: false`), OR take **1** `screen_capture` (`active_window: true`, `scale: 0.5`) and pass coordinates to `input_click_at` using the reported `logical_width`/`logical_height` (never raw `scale: 0.5` pixel coords!).
2. **Batch same-screen actions**: Execute all clicks/typing on that screen together (`input_sequence` or `&&`-chained `tether input` calls), always passing `--expect-window <substr>` / `expect_window` so `tether` aborts immediately if focus changes. Do **not** re-screenshot between fields on the same view.
3. **Verify once**: Take **1** `screen_capture` (or check `hypr_activewindow` / `clipboard_get` / `cdp_dom_summary`) after submitting, navigating, or when the UI layout changes.
4. **Return focus when done**: Once the GUI task is complete, if focus moved away from the starting window, return to it with `hypr_dispatch focuswindow address:<addr>` (or `tether hypr dispatch focuswindow address:<addr>`), unless the user asked to leave focus on the target app.

## Real Browser Workflow (Portable)

- Prefer the user's real, logged-in browser over a fresh isolated profile (`--user-data-dir=/tmp/...`), unless the user asks for an isolated session.
- Never hardcode browser binary names or launcher keybinds:
  1. Check `cdp_targets` first; if CDP is active on their running browser, use `cdp_dom_summary` + `cdp_click` (or `cdp_eval`) directly.
  2. Otherwise, check `hypr_clients` for an existing browser window and focus it (`hypr_dispatch focuswindow address:<addr>`), then interact with visible elements via `a11y_tree` + `input_click_at` or `screen_capture` + `input_click_at`. Only use `hypr_dispatch exec "xdg-open <url>"` to open a **brand-new URL not already on screen**.

## Policy & Safety

- Config: `~/.config/tether/config.json` (hot-reloaded via mtime, `SIGHUP`, or tray WebUI).
- Controls: `paused` (blocks all), `read_only` (allows queries & `screen_capture`/`clipboard_get`; blocks `exec`, `hypr_dispatch`, `input_*`, `clipboard_set`, mutating CDP), per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`), `allow_concurrent` (runs screen capture, keyboard typing, and mouse movement on separate concurrent lanes), and `input_speed` (`0.25`–`10.0` multiplier for typing/mouse cadence).
- Denylists: `exec_deny_patterns`, `path_deny_patterns`, `window_deny_patterns`, `cdp_deny_patterns` block sensitive windows (password managers, banking) and dangerous commands.
