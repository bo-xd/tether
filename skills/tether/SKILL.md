---
name: tether
description: Control the local Linux/Hyprland laptop, Wayland GUI, clipboard, terminal, and Chrome CDP via the zero-dependency tether MCP server or CLI.
---

# tether

Zero-dependency Go binary (`tether`, installed to `~/.local/bin/tether` via `make install`) for autonomous Linux/Hyprland/Wayland/Chrome control.

## MCP Setup (Claude Code, Codex CLI, Antigravity `agy`, DeepSeek)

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

## Core MCP Tools & CLI Equivalents

| Domain | MCP Tools | CLI |
|---|---|---|
| Shell | `exec` (`command`, `args`, `shell`, `dir`, `timeout_ms`, `full_output`) | `tether run [--shell] [--cwd dir] [--full-output] <cmd...>` |
| Hyprland | `hypr_workspaces`, `hypr_clients`, `hypr_activewindow`, `hypr_monitors`, `hypr_dispatch` (`verbose`) | `tether hypr [--verbose] <workspaces\|clients\|activewindow\|monitors\|dispatch ...>` |
| Screen | `screen_capture` (`active_window`, `region`, `format`, `quality`, `scale`, `output_path`, `wait_change`, `change_timeout_ms`) | `tether screen [--active-window] [--region "x,y wxh"] [--scale 0.5] [--output out.jpg] [--wait-change]` |
| A11y Tree | `a11y_tree` (`app`, `role`, `text`, `max_depth`, `max_items`), `a11y_act` (`ref`, `action`) | `tether a11y [--app substr] [--role substr] [--text substr] [--max-depth 12] [--max-items 80]` |
| Input | `input_type`, `input_key`, `input_move`, `input_click`, `input_double_click`, `input_click_at`, `input_drag`, `input_scroll`, `input_sequence` | `tether input [--dry-run] [--active-window] [--expect-window substr] <type\|key\|move\|move-abs\|click\|click-at\|scroll\|sequence>` |
| Clipboard | `clipboard_get`, `clipboard_set` | `wl-paste` / `wl-copy` |
| Chrome CDP | `cdp_launch`, `cdp_targets`, `cdp_navigate` (`wait_until`), `cdp_eval`, `cdp_dom_summary`, `cdp_click`, `cdp_type` (`submit`), `cdp_press_key`, `cdp_scroll`, `cdp_wait`, `cdp_sequence`, `cdp_screenshot` | `tether cdp [--port 9222] <targets\|navigate\|eval\|dom-summary\|screenshot>` |
| Tray Daemon | — | `tether tray` (D-Bus SNI + local settings WebUI + `$XDG_RUNTIME_DIR/tether.sock`) |

Notes:
- `hypr_dispatch`: Accepts Hyprland 0.56.2 Lua expressions (`hl.dsp.focus({ workspace = 2 })`) or translates legacy dispatchers (`exec`, `workspace`, `focuswindow`, `focusmonitor`, `focuscurrentorlast`, `focusurgentorlast`, `movefocus`, `swapwindow`, `moveactive`, `resizeactive`, `killactive`, `fullscreen`, `togglefloating`, `movetoworkspace`, `cyclenext`).
- `input_click_at` / `move-abs`: Uses **global logical** coordinates by default. Omit `screen_w`/`screen_h` (or pass `0`) to auto-resolve the multi-monitor logical desktop bounding box from `hypr_monitors`. Pass `--active-window` / `active_window: true` only when `(x, y)` is relative to the focused window's `at` origin (do **not** combine `active_window: true` with global `a11y_tree` `(cx, cy)` coords). Pointer moves follow a cubic deceleration curve; typing uses human-paced cadence with a `wl-copy` + `ctrl+v` fallback for non-ASCII characters. `expect_window` is enforced per step inside `input_sequence`.
- `cdp_*`: `target_id` is optional and defaults to the first active `page` target (or matches by URL/title substring).
- `screen_capture` & `cdp_screenshot`: Default to JPEG `quality: 60` to minimize tokens; pass `scale: 0.5` for smaller images. `screen_capture` reports image `width`/`height` plus `logical_width`/`logical_height`, `origin_x`/`origin_y`, and `scale`. When clicking from a `screen_capture`, always convert to logical coordinates (multiply image `(x, y)` by `logical_width / width`, never pass raw `scale: 0.5` or HiDPI pixel coords to `input_click_at`).
- `cdp_dom_summary` & `cdp_click`: Prefer over `cdp_screenshot` for web pages (`cdp_dom_summary` returns visible links/buttons/inputs with `selector`, viewport `(x, y, w, h)` coordinates, and `chrome_top`). Use `cdp_click` with `selector` or viewport `(x, y)` to click web elements in 1 call (or add `chrome_top` if using `input_click_at` with `active_window: true`).
- `a11y_tree` / `tether a11y`: Query AT-SPI2 over D-Bus for native/browser UI elements with global logical `(cx, cy)` screen coordinates without needing CDP or screenshots.

## Autonomous GUI Loop (Continuous & Non-Intrusive)

**Rule 1 — Never hijack the user's mouse or keyboard when background control works:**
- **Web tasks**: Always prefer **CDP** (`cdp_targets`, and if not running, call `cdp_launch` to start a CDP-enabled browser with its own profile—use `headless: true` for invisible work or `headless: false` when the user wants to watch). Then drive the page with `cdp_navigate(wait_until="load")`, `cdp_dom_summary`, `cdp_click`, `cdp_type`, `cdp_press_key`, `cdp_scroll`, `cdp_wait`, and `cdp_screenshot`. **CDP never touches `/dev/uinput`, never moves the user's physical cursor, and never steals window focus**, so the user can keep working uninterrupted.
- **Native desktop apps**: Prefer `a11y_tree` + `a11y_act` (`click`/`focus`) before falling back to `/dev/uinput`.

**Rule 2 — When `/dev/uinput` is required, use single-turn `act → settle → observe`:**
1. **Ground once**: Check `hypr_activewindow` / `hypr_clients` and record the starting window's `address` (usually the user's terminal/CLI) before switching focus.
   - Use `a11y_tree` (returns `ref` IDs like `e1` and global logical `(cx, cy)`) or **1** `screen_capture` (`active_window: true`, `scale: 0.5`).
2. **Batch + capture in ONE call**: Use `input_sequence` (or `input_click_at`) with `fast: true`, `expect_window: "<substr>"`, `capture_after: true`, `wait_change: true`, and `capture_scale: 0.5`. `tether` acts, waits for the UI/pixels to change (no blind `sleep`s!), and returns the new screenshot in the **same** tool call.
   - Pass `coord_space: "screen_capture"` (using coords directly from the last `screen_capture`) or `ref: "e1"` (from `a11y_tree`) so `tether` handles all coordinate scaling.
3. **Return focus when done**: Once the GUI task is complete, if focus moved away from the starting window, return to it with `hypr_dispatch focuswindow address:<addr>` (or `tether hypr dispatch focuswindow address:<addr>`), unless the user asked to leave focus on the target app.

## Browser Workflow (Background-Safe)

1. Check `cdp_targets` first; if CDP is already active, use `cdp_*` tools directly (`cdp_navigate` with `wait_until: "load"`, `cdp_dom_summary`, `cdp_type`, `cdp_click`, `cdp_wait`).
2. If no CDP endpoint is listening:
   - Call `cdp_launch` (spawns `helium-browser`/`chromium` with `--remote-debugging-port=9222` and an isolated `~/.config/tether/cdp-profile-9222` so it never collides with the user's active browser or steals their cursor/keyboard).
   - Only fall back to `hypr_clients` + `uinput` if the user explicitly asks to act inside an existing non-CDP window.

## Policy & Safety

- Config: `~/.config/tether/config.json` (hot-reloaded via mtime, `SIGHUP`, or tray WebUI).
- Controls: `paused` (blocks all), `read_only` (allows queries & `screen_capture`/`clipboard_get`; blocks `exec`, `hypr_dispatch`, `input_*`, `clipboard_set`, mutating CDP), per-subsystem toggles (`allow_exec`, `allow_hypr`, `allow_uinput`, `allow_cdp`, `allow_screen`), `allow_concurrent` (runs screen capture, keyboard typing, and mouse movement on separate concurrent lanes), and `input_speed` (`0.25`–`10.0` multiplier for typing/mouse cadence).
- Denylists: `exec_deny_patterns`, `path_deny_patterns`, `window_deny_patterns`, `cdp_deny_patterns` block sensitive windows (password managers, banking) and dangerous commands.
