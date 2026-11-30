package a11y

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"tether/internal/tray"
)

// Node represents an accessible UI element with screen-space coordinates.
type Node struct {
	App  string `json:"app,omitempty"`
	Role string `json:"role"`
	Name string `json:"name,omitempty"`
	X    int32  `json:"x"`
	Y    int32  `json:"y"`
	W    int32  `json:"w"`
	H    int32  `json:"h"`
	CX   int32  `json:"cx"`
	CY   int32  `json:"cy"`
}

// Options configures AT-SPI2 tree traversal.
type Options struct {
	App      string
	Role     string
	Text     string
	MaxDepth int
	MaxItems int
}

type accessibleRef struct {
	Dest string
	Path tray.ObjectPath
}

type extentsRect struct {
	X int32
	Y int32
	W int32
	H int32
}

var interactiveRoles = map[string]bool{
	"push button":   true,
	"toggle button": true,
	"check box":     true,
	"radio button":  true,
	"combo box":     true,
	"entry":         true,
	"password text": true,
	"text":          true,
	"link":          true,
	"menu item":     true,
	"page tab":      true,
	"slider":        true,
	"spin button":   true,
}

func matchesFilters(role, name string, opts Options) bool {
	if r := strings.TrimSpace(opts.Role); r != "" {
		if !strings.Contains(strings.ToLower(role), strings.ToLower(r)) {
			return false
		}
	}
	if t := strings.TrimSpace(opts.Text); t != "" {
		if !strings.Contains(strings.ToLower(name), strings.ToLower(t)) {
			return false
		}
	}
	return true
}

func isInterestingNode(role, name string, w, h int32) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	if interactiveRoles[role] {
		return true
	}
	return strings.TrimSpace(name) != "" && role != "panel" && role != "filler" && role != "section"
}

// closeOnCancel closes c if ctx is cancelled before the returned stop function is called.
func closeOnCancel(ctx context.Context, c io.Closer) func() {
	if ctx == nil || ctx.Done() == nil || c == nil {
		return func() {}
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
		})
		<-exited
	}
}

// QueryTree connects to the session AT-SPI2 bus and returns visible UI elements with screen coordinates.
func QueryTree(ctx context.Context, opts Options) ([]Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 12
	}
	if opts.MaxItems <= 0 {
		opts.MaxItems = 80
	}

	sess, err := tray.DialSessionBus()
	if err != nil {
		return nil, fmt.Errorf("a11y: session dbus: %w", err)
	}
	defer sess.Close()
	stopSessWatch := closeOnCancel(ctx, sess)
	defer stopSessWatch()

	addrMsg, err := sess.Call("org.a11y.Bus", "/org/a11y/bus", "org.a11y.Bus", "GetAddress", "")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("a11y: GetAddress: %w", err)
	}
	var a11yAddr string
	if err := tray.UnmarshalBody(addrMsg.Signature, addrMsg.Body, &a11yAddr); err != nil {
		return nil, fmt.Errorf("a11y: decode address: %w", err)
	}
	if a11yAddr == "" {
		return nil, fmt.Errorf("a11y: empty AT-SPI2 bus address")
	}

	bus, err := tray.DialAddress(a11yAddr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("a11y: dial AT-SPI2 bus: %w", err)
	}
	defer bus.Close()
	stopBusWatch := closeOnCancel(ctx, bus)
	defer stopBusWatch()

	rootChildren, err := getChildren(bus, "org.a11y.atspi.Registry", "/org/a11y/atspi/accessible/root")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("a11y: root GetChildren: %w", err)
	}

	var out []Node
	appFilter := strings.ToLower(strings.TrimSpace(opts.App))
	visited := make(map[string]bool)

	for _, appRef := range rootChildren {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if len(out) >= opts.MaxItems {
			break
		}
		appName := getName(bus, appRef.Dest, appRef.Path)
		if appFilter != "" && !strings.Contains(strings.ToLower(appName), appFilter) {
			continue
		}
		walkNode(ctx, bus, appName, appRef, 0, opts, visited, &out)
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return out, nil
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func walkNode(ctx context.Context, bus *tray.DBusConn, appName string, ref accessibleRef, depth int, opts Options, visited map[string]bool, out *[]Node) {
	if ctx.Err() != nil || depth > opts.MaxDepth || len(*out) >= opts.MaxItems {
		return
	}
	visitKey := ref.Dest + ":" + string(ref.Path)
	if visited[visitKey] {
		return
	}
	visited[visitKey] = true

	if depth > 0 {
		role := getRoleName(bus, ref.Dest, ref.Path)
		name := getName(bus, ref.Dest, ref.Path)
		if isInterestingNode(role, name, 1, 1) && matchesFilters(role, name, opts) {
			if rect, ok := getExtents(bus, ref.Dest, ref.Path); ok && rect.W > 0 && rect.H > 0 {
				trimmed := truncateRunes(strings.TrimSpace(name), 80)
				*out = append(*out, Node{
					App:  appName,
					Role: role,
					Name: trimmed,
					X:    rect.X,
					Y:    rect.Y,
					W:    rect.W,
					H:    rect.H,
					CX:   rect.X + rect.W/2,
					CY:   rect.Y + rect.H/2,
				})
				if len(*out) >= opts.MaxItems {
					return
				}
			}
		}
	}

	if depth >= opts.MaxDepth {
		return
	}
	children, err := getChildren(bus, ref.Dest, ref.Path)
	if err != nil {
		return
	}
	for _, ch := range children {
		if len(*out) >= opts.MaxItems {
			return
		}
		walkNode(ctx, bus, appName, ch, depth+1, opts, visited, out)
	}
}

func getChildren(bus *tray.DBusConn, dest string, path tray.ObjectPath) ([]accessibleRef, error) {
	msg, err := bus.Call(dest, path, "org.a11y.atspi.Accessible", "GetChildren", "")
	if err != nil {
		return nil, err
	}
	var refs []accessibleRef
	if err := tray.UnmarshalBody(msg.Signature, msg.Body, &refs); err != nil {
		return nil, err
	}
	return refs, nil
}

func getRoleName(bus *tray.DBusConn, dest string, path tray.ObjectPath) string {
	msg, err := bus.Call(dest, path, "org.a11y.atspi.Accessible", "GetRoleName", "")
	if err != nil {
		return ""
	}
	var role string
	if err := tray.UnmarshalBody(msg.Signature, msg.Body, &role); err != nil {
		return ""
	}
	return role
}

func getName(bus *tray.DBusConn, dest string, path tray.ObjectPath) string {
	msg, err := bus.Call(dest, path, "org.freedesktop.DBus.Properties", "Get", "ss", "org.a11y.atspi.Accessible", "Name")
	if err != nil {
		return ""
	}
	var v tray.Variant
	if err := tray.UnmarshalBody(msg.Signature, msg.Body, &v); err != nil {
		return ""
	}
	if s, ok := v.Value.(string); ok {
		return s
	}
	return ""
}

func getExtents(bus *tray.DBusConn, dest string, path tray.ObjectPath) (extentsRect, bool) {
	msg, err := bus.Call(dest, path, "org.a11y.atspi.Component", "GetExtents", "u", uint32(0))
	if err != nil {
		return extentsRect{}, false
	}
	var rect extentsRect
	if err := tray.UnmarshalBody(msg.Signature, msg.Body, &rect); err != nil {
		return extentsRect{}, false
	}
	return rect, true
}
