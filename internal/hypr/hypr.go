package hypr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxIPCResponseBytes = 64 << 20 // 64 MiB

// Client communicates with Hyprland over its native Unix domain sockets.
type Client struct {
	SocketPath      string
	EventSocketPath string
	Timeout         time.Duration
}

// NewClient constructs a Hyprland IPC client from environment variables.
func NewClient() (*Client, error) {
	sig := strings.TrimSpace(os.Getenv("HYPRLAND_INSTANCE_SIGNATURE"))
	if sig == "" {
		return nil, errors.New("hypr: HYPRLAND_INSTANCE_SIGNATURE is not set")
	}
	if strings.Contains(sig, "/") || strings.Contains(sig, "..") {
		return nil, fmt.Errorf("hypr: invalid HYPRLAND_INSTANCE_SIGNATURE %q", sig)
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	base := filepath.Join(runtimeDir, "hypr", sig)
	if _, err := os.Stat(filepath.Join(base, ".socket.sock")); err != nil {
		tmpBase := filepath.Join("/tmp/hypr", sig)
		if _, tErr := os.Stat(filepath.Join(tmpBase, ".socket.sock")); tErr == nil {
			base = tmpBase
		}
	}
	return &Client{
		SocketPath:      filepath.Join(base, ".socket.sock"),
		EventSocketPath: filepath.Join(base, ".socket2.sock"),
		Timeout:         5 * time.Second,
	}, nil
}

func watchContextClose(ctx context.Context, c io.Closer) func() {
	if ctx == nil || ctx.Done() == nil || c == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	var once sync.Once
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()
	return func() {
		once.Do(func() {
			close(done)
		})
		wg.Wait()
	}
}

// Send sends a raw Hyprland IPC command and returns the response bytes.
func (c *Client) Send(ctx context.Context, cmd string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.SocketPath == "" {
		return nil, errors.New("hypr: empty socket path")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var d net.Dialer
	d.Timeout = timeout
	conn, err := d.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("hypr: dial %s: %w", c.SocketPath, err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	stopWatch := watchContextClose(ctx, conn)
	defer stopWatch()

	if _, err := io.WriteString(conn, cmd); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("hypr: write %q: %w", cmd, err)
	}
	data, err := io.ReadAll(io.LimitReader(conn, maxIPCResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("hypr: read response: %w", err)
	}
	if len(data) > maxIPCResponseBytes {
		return nil, fmt.Errorf("hypr: response exceeds %d bytes", maxIPCResponseBytes)
	}
	return data, nil
}

// QueryJSON sends a `j/<endpoint>` command and returns raw JSON.
func (c *Client) QueryJSON(ctx context.Context, endpoint string) (json.RawMessage, error) {
	if !strings.HasPrefix(endpoint, "j/") {
		endpoint = "j/" + endpoint
	}
	data, err := c.Send(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(data))
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("hypr: invalid json from %s: %s", endpoint, trimmed)
	}
	return json.RawMessage(trimmed), nil
}

func (c *Client) Workspaces(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/workspaces")
}

func (c *Client) Clients(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/clients")
}

func (c *Client) ActiveWindow(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/activewindow")
}

func (c *Client) Monitors(ctx context.Context) (json.RawMessage, error) {
	return c.QueryJSON(ctx, "j/monitors")
}

// DesktopGeometry queries j/monitors and returns the logical desktop bounding box
// origin (minX, minY) and dimensions (width, height) in compositor coordinates.
func (c *Client) DesktopGeometry(ctx context.Context) (minX, minY, width, height int32, err error) {
	raw, err := c.Monitors(ctx)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var monitors []struct {
		X         int32   `json:"x"`
		Y         int32   `json:"y"`
		Width     int32   `json:"width"`
		Height    int32   `json:"height"`
		Scale     float64 `json:"scale"`
		Transform int32   `json:"transform"`
		Disabled  bool    `json:"disabled"`
	}
	if err := json.Unmarshal(raw, &monitors); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("hypr: decode monitors: %w", err)
	}
	if len(monitors) == 0 {
		return 0, 0, 0, 0, errors.New("hypr: no monitors returned")
	}
	var maxX, maxY int32
	found := false
	for _, m := range monitors {
		if m.Disabled || m.Width <= 0 || m.Height <= 0 {
			continue
		}
		scale := m.Scale
		if scale <= 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
			scale = 1.0
		}
		physW, physH := m.Width, m.Height
		if m.Transform%2 != 0 {
			physW, physH = physH, physW
		}
		lw := int32(math.Round(float64(physW) / scale))
		lh := int32(math.Round(float64(physH) / scale))
		right := m.X + lw
		bottom := m.Y + lh
		if !found {
			minX, minY = m.X, m.Y
			maxX, maxY = right, bottom
			found = true
			continue
		}
		if m.X < minX {
			minX = m.X
		}
		if m.Y < minY {
			minY = m.Y
		}
		if right > maxX {
			maxX = right
		}
		if bottom > maxY {
			maxY = bottom
		}
	}
	if !found {
		return 0, 0, 0, 0, errors.New("hypr: no active monitors returned")
	}
	w := maxX - minX
	h := maxY - minY
	if w <= 0 || h <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("hypr: invalid desktop bounds %dx%d", w, h)
	}
	return minX, minY, w, h, nil
}

// DesktopBounds queries j/monitors and returns total logical desktop bounds (width, height).
func (c *Client) DesktopBounds(ctx context.Context) (int32, int32, error) {
	_, _, w, h, err := c.DesktopGeometry(ctx)
	return w, h, err
}

// CursorPos returns the current pointer position (x, y) in compositor coordinates.
func (c *Client) CursorPos(ctx context.Context) (int32, int32, error) {
	raw, err := c.QueryJSON(ctx, "j/cursorpos")
	if err != nil {
		return 0, 0, err
	}
	var pos struct {
		X int32 `json:"x"`
		Y int32 `json:"y"`
	}
	if err := json.Unmarshal(raw, &pos); err != nil {
		return 0, 0, fmt.Errorf("hypr: decode cursorpos: %w", err)
	}
	return pos.X, pos.Y, nil
}

// CheckActiveWindowMatches verifies that the currently focused Hyprland window's
// class or title contains substr (case-insensitive). Returns nil if substr is empty.
func (c *Client) CheckActiveWindowMatches(ctx context.Context, substr string) error {
	substr = strings.TrimSpace(substr)
	if substr == "" {
		return nil
	}
	raw, err := c.ActiveWindow(ctx)
	if err != nil {
		return fmt.Errorf("hypr: check active window: %w", err)
	}
	var win struct {
		Class string `json:"class"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(raw, &win); err != nil {
		return fmt.Errorf("hypr: decode active window: %w", err)
	}
	if win.Class == "" && win.Title == "" {
		return fmt.Errorf("expected active window matching %q, but no window is focused", substr)
	}
	needle := strings.ToLower(substr)
	if strings.Contains(strings.ToLower(win.Class), needle) || strings.Contains(strings.ToLower(win.Title), needle) {
		return nil
	}
	return fmt.Errorf("active window %q (%s) does not match expected %q", win.Title, win.Class, substr)
}

// ActiveWindowOffset returns the (x, y) compositor origin of the currently focused window.
func (c *Client) ActiveWindowOffset(ctx context.Context) (int32, int32, error) {
	raw, err := c.ActiveWindow(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("hypr: active window offset: %w", err)
	}
	var win struct {
		At   [2]int32 `json:"at"`
		Size [2]int32 `json:"size"`
	}
	if err := json.Unmarshal(raw, &win); err != nil {
		return 0, 0, fmt.Errorf("hypr: decode active window offset: %w", err)
	}
	if win.Size[0] <= 0 || win.Size[1] <= 0 {
		return 0, 0, errors.New("hypr: no active window focused")
	}
	return win.At[0], win.At[1], nil
}

// Dispatch executes a Hyprland dispatcher command, translating legacy dispatchers
// to Hyprland 0.56.2 Lua expressions when needed.
func (c *Client) Dispatch(ctx context.Context, dispatcher string, args ...string) error {
	dispatcher = strings.TrimSpace(dispatcher)
	if dispatcher == "" {
		return errors.New("hypr: empty dispatcher")
	}
	expr := TranslateDispatcher(dispatcher, args...)
	cmd := "dispatch " + expr
	resp, err := c.Send(ctx, cmd)
	if err != nil {
		return err
	}
	out := strings.TrimSpace(string(resp))
	if out != "ok" {
		return fmt.Errorf("hypr: dispatch %q failed: %s", cmd, out)
	}
	return nil
}

// TranslateDispatcher converts legacy Hyprland dispatchers into Hyprland 0.56.2
// Lua dispatcher expressions, passing `hl.*` expressions through unchanged.
func TranslateDispatcher(dispatcher string, args ...string) string {
	dispatcher = strings.TrimSpace(dispatcher)
	if strings.HasPrefix(dispatcher, "hl.") {
		if len(args) == 0 {
			return dispatcher
		}
		return dispatcher + " " + strings.Join(args, " ")
	}
	joined := strings.TrimSpace(strings.Join(args, " "))
	switch dispatcher {
	case "exec":
		return fmt.Sprintf("hl.dsp.exec_cmd(%s)", luaQuote(joined))
	case "workspace":
		if !strings.HasPrefix(joined, "+") && !strings.HasPrefix(joined, "-") {
			if n, err := strconv.Atoi(joined); err == nil {
				return fmt.Sprintf("hl.dsp.focus({ workspace = %d })", n)
			}
		}
		return fmt.Sprintf("hl.dsp.focus({ workspace = %s })", luaQuote(joined))
	case "focuswindow":
		return fmt.Sprintf("hl.dsp.focus({ window = %s })", luaQuote(joined))
	case "focusmonitor":
		return fmt.Sprintf("hl.dsp.focus({ monitor = %s })", luaQuote(joined))
	case "focuscurrentorlast":
		return "hl.dsp.focus({ last = true })"
	case "focusurgentorlast":
		return "hl.dsp.focus({ urgent_or_last = true })"
	case "movefocus":
		return fmt.Sprintf("hl.dsp.focus({ direction = %s })", luaQuote(joined))
	case "swapwindow":
		return fmt.Sprintf("hl.dsp.window.swap({ direction = %s })", luaQuote(joined))
	case "moveactive":
		if dx, dy, ok := parseXYPair(joined); ok {
			return fmt.Sprintf("hl.dsp.window.move({ x = %d, y = %d })", dx, dy)
		}
		return fmt.Sprintf("hl.dsp.window.move({ direction = %s })", luaQuote(joined))
	case "resizeactive":
		if dx, dy, ok := parseXYPair(joined); ok {
			return fmt.Sprintf("hl.dsp.window.resize({ x = %d, y = %d })", dx, dy)
		}
		return fmt.Sprintf("hl.dsp.window.resize(%s)", luaQuote(joined))
	case "killactive":
		return "hl.dsp.window.close()"
	case "fullscreen":
		return "hl.dsp.window.fullscreen()"
	case "togglefloating":
		return "hl.dsp.window.float()"
	case "movetoworkspace":
		if !strings.HasPrefix(joined, "+") && !strings.HasPrefix(joined, "-") {
			if n, err := strconv.Atoi(joined); err == nil {
				return fmt.Sprintf("hl.dsp.window.move({ workspace = %d })", n)
			}
		}
		return fmt.Sprintf("hl.dsp.window.move({ workspace = %s })", luaQuote(joined))
	case "cyclenext":
		return "hl.dsp.window.cycle_next()"
	default:
		if len(args) == 0 {
			return dispatcher
		}
		return dispatcher + " " + joined
	}
}

// luaQuote formats s as a double-quoted Lua string literal, using decimal escapes
// for control bytes so it is valid across all Lua versions.
func parseXYPair(s string) (int, int, bool) {
	fields := strings.Fields(s)
	if len(fields) != 2 {
		return 0, 0, false
	}
	x, ex := strconv.Atoi(fields[0])
	y, ey := strconv.Atoi(fields[1])
	if ex != nil || ey != nil {
		return 0, 0, false
	}
	return x, y, true
}

func luaQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03d`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// QueryCompact queries a Hyprland JSON endpoint and strips noisy fields unless verbose is true.
func (c *Client) QueryCompact(ctx context.Context, endpoint string, verbose bool) (json.RawMessage, error) {
	raw, err := c.QueryJSON(ctx, endpoint)
	if err != nil || verbose {
		return raw, err
	}
	switch strings.TrimPrefix(endpoint, "j/") {
	case "clients":
		return CompactJSONArray(raw, []string{"address", "class", "title", "workspace", "at", "size", "floating", "fullscreen"})
	case "workspaces":
		return CompactJSONArray(raw, []string{"id", "name", "monitor", "windows", "hasfullscreen"})
	case "monitors":
		return CompactJSONArray(raw, []string{"id", "name", "width", "height", "refreshRate", "x", "y", "scale", "transform", "activeWorkspace", "focused"})
	default:
		return raw, nil
	}
}

// CompactJSONArray keeps only the specified keys from each object in a JSON array.
func CompactJSONArray(raw json.RawMessage, keepKeys []string) (json.RawMessage, error) {
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return raw, nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		compact := make(map[string]any, len(keepKeys))
		for _, k := range keepKeys {
			if v, ok := item[k]; ok {
				compact[k] = v
			}
		}
		out = append(out, compact)
	}
	return json.Marshal(out)
}

// Event represents a parsed line from Hyprland's .socket2.sock.
type Event struct {
	Name string `json:"name"`
	Data string `json:"data"`
}

// SubscribeEvents streams events from .socket2.sock until ctx is cancelled or EOF.
func (c *Client) SubscribeEvents(ctx context.Context, handler func(Event) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.EventSocketPath == "" {
		return errors.New("hypr: empty event socket path")
	}
	if handler == nil {
		return errors.New("hypr: nil event handler")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.EventSocketPath)
	if err != nil {
		return fmt.Errorf("hypr: dial event socket %s: %w", c.EventSocketPath, err)
	}
	defer conn.Close()

	stopWatch := watchContextClose(ctx, conn)
	defer stopWatch()

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if line == "" {
			continue
		}
		name, data, _ := strings.Cut(line, ">>")
		if err := handler(Event{Name: name, Data: data}); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return scanner.Err()
}
