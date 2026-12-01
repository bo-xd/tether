package hypr

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startMockHyprSocket(t *testing.T, handler func(cmd string) string) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), ".socket.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				n, err := c.Read(buf)
				if err != nil && err != io.EOF {
					return
				}
				resp := handler(strings.TrimSpace(string(buf[:n])))
				_, _ = io.WriteString(c, resp)
			}(conn)
		}
	}()
	return sockPath
}

func TestQueryAndDispatch(t *testing.T) {
	sock := startMockHyprSocket(t, func(cmd string) string {
		switch cmd {
		case "j/workspaces":
			return `[{"id":1,"name":"1","monitor":"eDP-1","windows":2,"hasfullscreen":false,"lastwindow":"0x1","lastwindowtitle":"sh"}]`
		case "j/clients":
			return `[{"address":"0x1","class":"kitty","title":"sh","grouped":[],"tags":[],"swallowing":"0x0"}]`
		case "j/activewindow":
			return `{"address":"0x1","title":"shell"}`
		case "j/monitors":
			return `[{"id":0,"name":"eDP-1","width":2880,"height":1800,"availableModes":["2880x1800@60Hz"]}]`
		case "dispatch hl.dsp.focus({ workspace = 2 })":
			return "ok"
		case "dispatch hl.dsp.exec_cmd(\"kitty\")":
			return "ok"
		default:
			return "unknown request"
		}
	})

	c := &Client{SocketPath: sock, Timeout: time.Second}
	ctx := context.Background()

	if ws, err := c.Workspaces(ctx); err != nil || !strings.Contains(string(ws), `"name":"1"`) {
		t.Fatalf("Workspaces failed: %v, %s", err, ws)
	}
	if cl, err := c.Clients(ctx); err != nil || !strings.Contains(string(cl), `"kitty"`) {
		t.Fatalf("Clients failed: %v, %s", err, cl)
	}
	if aw, err := c.ActiveWindow(ctx); err != nil || !strings.Contains(string(aw), `"shell"`) {
		t.Fatalf("ActiveWindow failed: %v, %s", err, aw)
	}
	if mon, err := c.Monitors(ctx); err != nil || !strings.Contains(string(mon), `"eDP-1"`) {
		t.Fatalf("Monitors failed: %v, %s", err, mon)
	}
	if err := c.Dispatch(ctx, "workspace", "2"); err != nil {
		t.Fatalf("Dispatch workspace failed: %v", err)
	}
	if err := c.Dispatch(ctx, "hl.dsp.exec_cmd(\"kitty\")"); err != nil {
		t.Fatalf("Dispatch hl.* failed: %v", err)
	}
	if err := c.Dispatch(ctx, "badcmd"); err == nil {
		t.Fatal("expected error for badcmd")
	}

	compactClients, err := c.QueryCompact(ctx, "clients", false)
	if err != nil || strings.Contains(string(compactClients), "grouped") || !strings.Contains(string(compactClients), "kitty") {
		t.Fatalf("QueryCompact clients failed: %v, %s", err, compactClients)
	}
	verboseClients, err := c.QueryCompact(ctx, "clients", true)
	if err != nil || !strings.Contains(string(verboseClients), "grouped") {
		t.Fatalf("QueryCompact verbose clients failed: %v, %s", err, verboseClients)
	}
}

func TestTranslateDispatcher(t *testing.T) {
	cases := []struct {
		disp string
		args []string
		want string
	}{
		{"hl.dsp.window.close()", nil, "hl.dsp.window.close()"},
		{"exec", []string{"kitty", "--single-instance"}, `hl.dsp.exec_cmd("kitty --single-instance")`},
		{"workspace", []string{"3"}, "hl.dsp.focus({ workspace = 3 })"},
		{"workspace", []string{"+1"}, `hl.dsp.focus({ workspace = "+1" })`},
		{"workspace", []string{"-1"}, `hl.dsp.focus({ workspace = "-1" })`},
		{"movetoworkspace", []string{"+1"}, `hl.dsp.window.move({ workspace = "+1" })`},
		{"movetoworkspace", []string{"-1"}, `hl.dsp.window.move({ workspace = "-1" })`},
		{"killactive", nil, "hl.dsp.window.close()"},
		{"fullscreen", nil, "hl.dsp.window.fullscreen()"},
		{"togglefloating", nil, "hl.dsp.window.float()"},
		{"movetoworkspace", []string{"4"}, "hl.dsp.window.move({ workspace = 4 })"},
		{"cyclenext", nil, "hl.dsp.window.cycle_next()"},
		{"focuswindow", []string{"address:0x55a1b2c3"}, `hl.dsp.focus({ window = "address:0x55a1b2c3" })`},
		{"focusmonitor", []string{"DP-1"}, `hl.dsp.focus({ monitor = "DP-1" })`},
		{"focuscurrentorlast", nil, "hl.dsp.focus({ last = true })"},
		{"focusurgentorlast", nil, "hl.dsp.focus({ urgent_or_last = true })"},
		{"movefocus", []string{"r"}, `hl.dsp.focus({ direction = "r" })`},
		{"swapwindow", []string{"l"}, `hl.dsp.window.swap({ direction = "l" })`},
		{"moveactive", []string{"10", "-20"}, "hl.dsp.window.move({ x = 10, y = -20 })"},
		{"resizeactive", []string{"40", "20"}, "hl.dsp.window.resize({ x = 40, y = 20 })"},
		{"focuswindow", []string{`title:foo "bar"\baz`}, `hl.dsp.focus({ window = "title:foo \"bar\"\\baz" })`},
		{"exec", []string{"printf '\x01\n'"}, `hl.dsp.exec_cmd("printf '\001\n'")`},
	}
	for _, tc := range cases {
		if got := TranslateDispatcher(tc.disp, tc.args...); got != tc.want {
			t.Errorf("TranslateDispatcher(%q, %v) = %q, want %q", tc.disp, tc.args, got, tc.want)
		}
	}
}

func TestDesktopBounds(t *testing.T) {
	sock := startMockHyprSocket(t, func(cmd string) string {
		if cmd == "j/monitors" {
			return `[{"id":0,"x":0,"y":0,"width":2880,"height":1800},{"id":1,"x":2880,"y":200,"width":1920,"height":1080}]`
		}
		return "unknown"
	})
	c := &Client{SocketPath: sock, Timeout: time.Second}
	w, h, err := c.DesktopBounds(context.Background())
	if err != nil {
		t.Fatalf("DesktopBounds failed: %v", err)
	}
	if w != 4800 || h != 1800 {
		t.Fatalf("DesktopBounds = (%d, %d), want (4800, 1800)", w, h)
	}

	emptySock := startMockHyprSocket(t, func(cmd string) string {
		return `[]`
	})
	ec := &Client{SocketPath: emptySock, Timeout: time.Second}
	if _, _, err := ec.DesktopBounds(context.Background()); err == nil {
		t.Fatal("expected error for empty monitors")
	}

	cases := []struct {
		name     string
		monitors string
		wantMinX int32
		wantMinY int32
		wantW    int32
		wantH    int32
	}{
		{
			name:     "hidpi scale 2",
			monitors: `[{"id":0,"x":0,"y":0,"width":2880,"height":1800,"scale":2,"transform":0}]`,
			wantW:    1440,
			wantH:    900,
		},
		{
			name:     "odd transform swaps width and height",
			monitors: `[{"id":0,"x":0,"y":0,"width":1920,"height":1080,"scale":1,"transform":1}]`,
			wantW:    1080,
			wantH:    1920,
		},
		{
			name:     "transform 3 with scale 2",
			monitors: `[{"id":0,"x":0,"y":0,"width":2880,"height":1800,"scale":2,"transform":3}]`,
			wantW:    900,
			wantH:    1440,
		},
		{
			name:     "transform 2 keeps orientation",
			monitors: `[{"id":0,"x":0,"y":0,"width":1920,"height":1080,"scale":1.5,"transform":2}]`,
			wantW:    1280,
			wantH:    720,
		},
		{
			name:     "multi-monitor with negative origin and mixed scale",
			monitors: `[{"id":0,"x":-1920,"y":-100,"width":1920,"height":1080,"scale":1,"transform":0},{"id":1,"x":0,"y":0,"width":2880,"height":1800,"scale":2,"transform":0}]`,
			wantMinX: -1920,
			wantMinY: -100,
			wantW:    3360,
			wantH:    1080,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := startMockHyprSocket(t, func(cmd string) string {
				if cmd == "j/monitors" {
					return tc.monitors
				}
				return "unknown"
			})
			mc := &Client{SocketPath: ms, Timeout: time.Second}
			minX, minY, gw, gh, err := mc.DesktopGeometry(context.Background())
			if err != nil {
				t.Fatalf("DesktopGeometry failed: %v", err)
			}
			if minX != tc.wantMinX || minY != tc.wantMinY || gw != tc.wantW || gh != tc.wantH {
				t.Fatalf("DesktopGeometry = (%d, %d, %d, %d), want (%d, %d, %d, %d)",
					minX, minY, gw, gh, tc.wantMinX, tc.wantMinY, tc.wantW, tc.wantH)
			}
			bw, bh, err := mc.DesktopBounds(context.Background())
			if err != nil {
				t.Fatalf("DesktopBounds failed: %v", err)
			}
			if bw != tc.wantW || bh != tc.wantH {
				t.Fatalf("DesktopBounds = (%d, %d), want (%d, %d)", bw, bh, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestSubscribeEvents(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), ".socket2.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "workspace>>2\nactivewindow>>kitty,shell\n")
	}()

	c := &Client{EventSocketPath: sockPath}
	var got []Event
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err = c.SubscribeEvents(ctx, func(ev Event) error {
		got = append(got, ev)
		if len(got) == 2 {
			cancel()
		}
		return nil
	})
	if err != nil && err != context.Canceled {
		t.Fatalf("SubscribeEvents error: %v", err)
	}
	if len(got) != 2 || got[0].Name != "workspace" || got[0].Data != "2" || got[1].Name != "activewindow" {
		t.Fatalf("unexpected events: %+v", got)
	}
}

func TestSendContextCancel(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), ".socket.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	accepted := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
	}()

	c := &Client{SocketPath: sockPath, Timeout: 5 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-accepted
		cancel()
	}()

	start := time.Now()
	_, err = c.Send(ctx, "j/workspaces")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Send took too long to abort on cancel: %v", time.Since(start))
	}
}

func TestSubscribeEventsNilHandler(t *testing.T) {
	c := &Client{EventSocketPath: "/tmp/nonexistent.sock"}
	if err := c.SubscribeEvents(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil handler")
	}
}

func TestSubscribeEventsStopsImmediatelyOnCancelAndSkipsEmptyLines(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), ".socket2.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "\nworkspace>>1\nworkspace>>2\nworkspace>>3\n")
	}()

	c := &Client{EventSocketPath: sockPath}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var got []Event
	err = c.SubscribeEvents(ctx, func(ev Event) error {
		got = append(got, ev)
		if len(got) == 1 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if len(got) != 1 || got[0].Name != "workspace" || got[0].Data != "1" {
		t.Fatalf("expected only first non-empty event before cancel, got %+v", got)
	}
}

func TestDisabledMonitorsTransformCompactAndLargeEvent(t *testing.T) {
	// 1. Disabled monitor at (0,0) must not stretch DesktopGeometry origin.
	sock := startMockHyprSocket(t, func(cmd string) string {
		if cmd == "j/monitors" {
			return `[
				{"id":0,"name":"eDP-1","x":0,"y":0,"width":2880,"height":1800,"scale":2,"transform":0,"disabled":true},
				{"id":1,"name":"DP-1","x":1920,"y":100,"width":1920,"height":1080,"scale":1,"transform":1,"disabled":false,"availableModes":["1920x1080@60Hz"]}
			]`
		}
		return "unknown"
	})
	c := &Client{SocketPath: sock, Timeout: time.Second}
	minX, minY, w, h, err := c.DesktopGeometry(context.Background())
	if err != nil {
		t.Fatalf("DesktopGeometry: %v", err)
	}
	if minX != 1920 || minY != 100 || w != 1080 || h != 1920 {
		t.Fatalf("DesktopGeometry = (%d,%d %dx%d), want (1920,100 1080x1920)", minX, minY, w, h)
	}

	// 2. QueryCompact monitors preserves "transform" while stripping "availableModes".
	compactMon, err := c.QueryCompact(context.Background(), "monitors", false)
	if err != nil {
		t.Fatalf("QueryCompact monitors: %v", err)
	}
	if !strings.Contains(string(compactMon), `"transform":1`) || strings.Contains(string(compactMon), "availableModes") {
		t.Fatalf("unexpected compact monitors JSON: %s", compactMon)
	}

	// 3. Whitespace-only dispatcher rejected; path-traversal HYPRLAND_INSTANCE_SIGNATURE rejected.
	if err := c.Dispatch(context.Background(), "   "); err == nil {
		t.Fatal("expected error for whitespace-only dispatcher")
	}
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "../escape")
	if _, err := NewClient(); err == nil {
		t.Fatal("expected error for path-traversal HYPRLAND_INSTANCE_SIGNATURE")
	}

	// 4. SubscribeEvents handles lines > 64 KiB (default Scanner limit).
	evSock := filepath.Join(t.TempDir(), ".socket2.sock")
	ln, err := net.Listen("unix", evSock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	bigPayload := strings.Repeat("x", 100*1024)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "activewindow>>kitty,"+bigPayload+"\n")
	}()

	ec := &Client{EventSocketPath: evSock}
	var gotEv []Event
	if err := ec.SubscribeEvents(context.Background(), func(ev Event) error {
		gotEv = append(gotEv, ev)
		return nil
	}); err != nil {
		t.Fatalf("SubscribeEvents >64KiB line failed: %v", err)
	}
	if len(gotEv) != 1 || len(gotEv[0].Data) != len("kitty,")+len(bigPayload) {
		t.Fatalf("unexpected large event: count=%d len=%d", len(gotEv), len(gotEv[0].Data))
	}
}
