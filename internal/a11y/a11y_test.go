package a11y

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"tether/internal/tray"
)

func TestIsInterestingNode(t *testing.T) {
	if isInterestingNode("push button", "", 0, 20) {
		t.Fatal("expected zero-width element to be ignored")
	}
	if !isInterestingNode("push button", "", 100, 32) {
		t.Fatal("expected interactive push button with positive bounds to be included")
	}
	if !isInterestingNode("entry", "Email", 200, 36) {
		t.Fatal("expected entry with positive bounds to be included")
	}
	if isInterestingNode("panel", "container", 500, 500) {
		t.Fatal("expected generic panel container to be filtered")
	}
	if !isInterestingNode("heading", "Welcome", 400, 40) {
		t.Fatal("expected named heading to be included")
	}
}

func TestMatchesFilters(t *testing.T) {
	if !matchesFilters("push button", "Analyze me", Options{}) {
		t.Fatal("empty filters should match")
	}
	if !matchesFilters("push button", "Analyze me", Options{Role: "button", Text: "analyze"}) {
		t.Fatal("case-insensitive role/text substring should match")
	}
	if matchesFilters("entry", "Email", Options{Role: "button"}) {
		t.Fatal("mismatched role should not match")
	}
	if matchesFilters("push button", "Submit", Options{Text: "cancel"}) {
		t.Fatal("mismatched text should not match")
	}
}

func TestTruncateRunesUTF8Safe(t *testing.T) {
	s := strings.Repeat("a", 79) + "—end"
	got := truncateRunes(s, 80)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateRunes produced invalid UTF-8: %q", got)
	}
	if len([]rune(got)) != 80 {
		t.Fatalf("expected 80 runes, got %d", len([]rune(got)))
	}
}

type mockCloser struct {
	closed atomic.Bool
	ch     chan struct{}
}

func (m *mockCloser) Close() error {
	if m.closed.CompareAndSwap(false, true) && m.ch != nil {
		close(m.ch)
	}
	return nil
}

func TestQueryTreeCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := QueryTree(ctx, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestCloseOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	mc := &mockCloser{ch: make(chan struct{})}
	stop := closeOnCancel(ctx, mc)
	cancel()

	select {
	case <-mc.ch:
	case <-time.After(time.Second):
		t.Fatal("expected closer to be closed on ctx cancellation")
	}
	stop()

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	mc2 := &mockCloser{}
	stop2 := closeOnCancel(ctx2, mc2)
	stop2()
	stop2() // idempotent
	cancel2()
	time.Sleep(10 * time.Millisecond)
	if mc2.closed.Load() {
		t.Fatal("expected closer not to be closed after stop()")
	}

	// Nil context and nil closer should not panic.
	closeOnCancel(nil, nil)()
	closeOnCancel(context.Background(), nil)()
}

func startMockDBusBus(t *testing.T, onCall func(msg *tray.DBusMessage) (string, []any, error)) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "bus.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var nextSerial atomic.Uint32
	nextSerial.Store(10)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				// Read SASL NUL + AUTH EXTERNAL + BEGIN
				if b, err := r.ReadByte(); err != nil || b != 0 {
					return
				}
				if _, err := r.ReadString('\n'); err != nil {
					return
				}
				if _, err := io.WriteString(c, "OK 0123456789abcdef\r\n"); err != nil {
					return
				}
				if _, err := r.ReadString('\n'); err != nil {
					return
				}

				for {
					msg, err := tray.ReadMessage(r)
					if err != nil {
						return
					}
					if msg.Type != tray.MsgMethodCall {
						continue
					}
					var sig string
					var args []any
					var callErr error
					if msg.Interface == "org.freedesktop.DBus" && msg.Member == "Hello" {
						sig = "s"
						args = []any{":1.1"}
					} else {
						sig, args, callErr = onCall(msg)
					}
					var reply *tray.DBusMessage
					if callErr != nil {
						body, _ := tray.MarshalBody("s", callErr.Error())
						reply = &tray.DBusMessage{
							Type:        tray.MsgError,
							Serial:      nextSerial.Add(1),
							ErrorName:   "org.freedesktop.DBus.Error.Failed",
							ReplySerial: msg.Serial,
							Destination: ":1.1",
							Signature:   "s",
							Body:        body,
						}
					} else {
						body, err := tray.MarshalBody(sig, args...)
						if err != nil {
							return
						}
						reply = &tray.DBusMessage{
							Type:        tray.MsgMethodReturn,
							Serial:      nextSerial.Add(1),
							ReplySerial: msg.Serial,
							Destination: ":1.1",
							Signature:   sig,
							Body:        body,
						}
					}
					raw, err := tray.EncodeMessage(reply)
					if err != nil {
						return
					}
					if _, err := c.Write(raw); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return "unix:path=" + sockPath
}

func TestQueryTreeEndToEndFiltersVisibilityAndCycles(t *testing.T) {
	type mockObj struct {
		role     string
		name     string
		extents  extentsRect
		states   []uint32
		children []accessibleRef
	}
	visibleState := []uint32{atspiStateVisible | atspiStateShowing, 0}
	hiddenState := []uint32{1 << 8, 0} // ENABLED only, neither VISIBLE nor SHOWING
	defunctState := []uint32{atspiStateVisible | atspiStateShowing | atspiStateDefunct, 0}

	var getNameCalls atomic.Int32
	objects := map[string]mockObj{
		"org.a11y.atspi.Registry:/org/a11y/atspi/accessible/root": {
			children: []accessibleRef{
				{Dest: ":1.10", Path: "/app/firefox"},
				{Dest: ":1.11", Path: "/app/kitty"},
			},
		},
		":1.10:/app/firefox": {
			role: "application",
			name: "Firefox",
			children: []accessibleRef{
				{Dest: ":1.10", Path: "/app/firefox/panel"},
			},
		},
		// Generic panel container with a cycle back to itself -> GetName should NOT be called on panel!
		":1.10:/app/firefox/panel": {
			role: "panel",
			name: "IgnoredPanel",
			children: []accessibleRef{
				{Dest: ":1.10", Path: "/app/firefox/panel"}, // cycle!
				{Dest: ":1.10", Path: "/app/firefox/btn_ok"},
				{Dest: ":1.10", Path: "/app/firefox/btn_hidden"},
				{Dest: ":1.10", Path: "/app/firefox/btn_defunct"},
				{Dest: ":1.10", Path: "/app/firefox/btn_offscreen"},
			},
		},
		":1.10:/app/firefox/btn_ok": {
			role:    "button", // GTK4/AT-SPI 2.46+ "button" role
			name:    "Sign In",
			extents: extentsRect{X: 100, Y: 200, W: 80, H: 40},
			states:  visibleState,
		},
		":1.10:/app/firefox/btn_hidden": {
			role:    "push button",
			name:    "Hidden Tab Button",
			extents: extentsRect{X: 100, Y: 200, W: 80, H: 40},
			states:  hiddenState,
		},
		":1.10:/app/firefox/btn_defunct": {
			role:    "push button",
			name:    "Destroyed Button",
			extents: extentsRect{X: 100, Y: 200, W: 80, H: 40},
			states:  defunctState,
		},
		":1.10:/app/firefox/btn_offscreen": {
			role:    "push button",
			name:    "Offscreen Sentinel",
			extents: extentsRect{X: math.MinInt32, Y: 0, W: 80, H: 40},
			states:  visibleState,
		},
		":1.11:/app/kitty": {
			role: "application",
			name: "kitty",
			children: []accessibleRef{
				{Dest: ":1.11", Path: "/app/kitty/term"},
			},
		},
		":1.11:/app/kitty/term": {
			role:    "terminal",
			name:    "zsh",
			extents: extentsRect{X: 10, Y: 20, W: 800, H: 600},
			states:  visibleState,
		},
	}

	a11yAddr := startMockDBusBus(t, func(msg *tray.DBusMessage) (string, []any, error) {
		key := msg.Destination + ":" + string(msg.Path)
		obj, ok := objects[key]
		if !ok {
			return "", nil, errors.New("not found")
		}
		switch {
		case msg.Interface == "org.a11y.atspi.Accessible" && msg.Member == "GetChildren":
			return "a(so)", []any{obj.children}, nil
		case msg.Interface == "org.a11y.atspi.Accessible" && msg.Member == "GetRoleName":
			return "s", []any{obj.role}, nil
		case msg.Interface == "org.a11y.atspi.Accessible" && msg.Member == "GetState":
			return "au", []any{obj.states}, nil
		case msg.Interface == "org.freedesktop.DBus.Properties" && msg.Member == "Get":
			if msg.Path == "/app/firefox/panel" {
				getNameCalls.Add(1)
			}
			return "v", []any{tray.Variant{Sig: "s", Value: obj.name}}, nil
		case msg.Interface == "org.a11y.atspi.Component" && msg.Member == "GetExtents":
			return "(iiii)", []any{obj.extents}, nil
		default:
			return "", nil, errors.New("unknown method")
		}
	})

	sessAddr := startMockDBusBus(t, func(msg *tray.DBusMessage) (string, []any, error) {
		if msg.Interface == "org.a11y.Bus" && msg.Member == "GetAddress" {
			return "s", []any{a11yAddr}, nil
		}
		return "", nil, errors.New("unexpected session call")
	})
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", sessAddr)

	nodes, err := QueryTree(context.Background(), Options{})
	if err != nil {
		t.Fatalf("QueryTree failed: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("expected 2 visible nodes (Sign In + zsh), got %d: %+v", len(nodes), nodes)
	}
	if nodes[0].App != "Firefox" || nodes[0].Role != "button" || nodes[0].Name != "Sign In" || nodes[0].CX != 140 || nodes[0].CY != 220 {
		t.Fatalf("unexpected first node: %+v", nodes[0])
	}
	if nodes[1].App != "kitty" || nodes[1].Name != "zsh" {
		t.Fatalf("unexpected second node: %+v", nodes[1])
	}
	if getNameCalls.Load() != 0 {
		t.Fatalf("expected panel container GetName to be skipped, got %d calls", getNameCalls.Load())
	}

	// App + Role filter
	filtered, err := QueryTree(nil, Options{App: "fire", Role: "button"})
	if err != nil || len(filtered) != 1 || filtered[0].Name != "Sign In" {
		t.Fatalf("QueryTree filtered failed: %v, %+v", err, filtered)
	}
}
