package a11y

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"tether/internal/tray"
)

const (
	// AT-SPI2 AtspiStateType bit positions (low uint32 of GetState "au").
	atspiStateDefunct   uint32 = 1 << 6
	atspiStateIconified uint32 = 1 << 15
	atspiStateShowing   uint32 = 1 << 25
	atspiStateVisible   uint32 = 1 << 30

	maxVisitedNodes  = 2500
	maxCoordAbs      = 100000
	defaultQueryWait = 10 * time.Second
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
	"button":          true,
	"push button":     true,
	"toggle button":   true,
	"switch":          true,
	"check box":       true,
	"radio button":    true,
	"combo box":       true,
	"entry":           true,
	"editbar":         true,
	"password text":   true,
	"text":            true,
	"link":            true,
	"menu item":       true,
	"check menu item": true,
	"radio menu item": true,
	"page tab":        true,
	"slider":          true,
	"spin button":     true,
}

var ignoredContainerRoles = map[string]bool{
	"":                 true,
	"panel":            true,
	"filler":           true,
	"section":          true,
	"redundant object": true,
}

func matchesRoleFilter(role, roleFilter string) bool {
	if r := strings.TrimSpace(roleFilter); r != "" {
		return strings.Contains(strings.ToLower(role), strings.ToLower(r))
	}
	return true
}

func matchesFilters(role, name string, opts Options) bool {
	if !matchesRoleFilter(role, opts.Role) {
		return false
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
	return strings.TrimSpace(name) != "" && !ignoredContainerRoles[role]
}

func isValidExtents(r extentsRect) bool {
	return r.W > 0 && r.H > 0 &&
		r.W <= maxCoordAbs && r.H <= maxCoordAbs &&
		r.X >= -maxCoordAbs && r.X <= maxCoordAbs &&
		r.Y >= -maxCoordAbs && r.Y <= maxCoordAbs
}

func isStateVisible(states []uint32) bool {
	if len(states) == 0 || states[0] == 0 {
		return true
	}
	lo := states[0]
	if lo&(atspiStateDefunct|atspiStateIconified) != 0 {
		return false
	}
	return lo&(atspiStateShowing|atspiStateVisible) != 0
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
func QueryTree(parentCtx context.Context, opts Options) ([]Node, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := parentCtx.Err(); err != nil {
		return nil, err
	}
	ctx := parentCtx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parentCtx, defaultQueryWait)
		defer cancel()
	}
	wrapCtxErr := func() error {
		if err := parentCtx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("a11y: query timed out after %v: %w", defaultQueryWait, ctx.Err())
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
			return nil, wrapCtxErr()
		}
		return nil, fmt.Errorf("a11y: GetAddress: %w (is AT-SPI2 / at-spi-bus-launcher active?)", err)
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
			return nil, wrapCtxErr()
		}
		return nil, fmt.Errorf("a11y: dial AT-SPI2 bus: %w", err)
	}
	defer bus.Close()

	return queryBusTree(ctx, parentCtx, bus, opts)
}

func queryBusTree(ctx, parentCtx context.Context, bus *tray.DBusConn, opts Options) ([]Node, error) {
	stopBusWatch := closeOnCancel(ctx, bus)
	defer stopBusWatch()

	wrapCtxErr := func() error {
		if parentCtx != nil {
			if err := parentCtx.Err(); err != nil {
				return err
			}
		}
		return fmt.Errorf("a11y: query timed out: %w", ctx.Err())
	}

	rootChildren, err := getChildren(bus, "org.a11y.atspi.Registry", "/org/a11y/atspi/accessible/root")
	if err != nil {
		if ctx.Err() != nil {
			return nil, wrapCtxErr()
		}
		return nil, fmt.Errorf("a11y: root GetChildren: %w", err)
	}

	out := make([]Node, 0)
	appFilter := strings.ToLower(strings.TrimSpace(opts.App))
	visited := make(map[string]bool)

	for _, appRef := range rootChildren {
		if ctx.Err() != nil {
			return out, wrapCtxErr()
		}
		if len(out) >= opts.MaxItems || len(visited) >= maxVisitedNodes {
			break
		}
		if appRef.Dest == "" || appRef.Path == "" {
			continue
		}
		appName := getName(bus, appRef.Dest, appRef.Path)
		if appFilter != "" && !strings.Contains(strings.ToLower(appName), appFilter) {
			continue
		}
		walkNode(ctx, bus, appName, appRef, 0, opts, visited, &out)
	}
	if ctx.Err() != nil {
		return out, wrapCtxErr()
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
	if ctx.Err() != nil || depth > opts.MaxDepth || len(*out) >= opts.MaxItems || len(visited) >= maxVisitedNodes {
		return
	}
	if ref.Dest == "" || ref.Path == "" {
		return
	}
	visitKey := ref.Dest + ":" + string(ref.Path)
	if visited[visitKey] {
		return
	}
	visited[visitKey] = true

	if depth > 0 {
		role := getRoleName(bus, ref.Dest, ref.Path)
		if !ignoredContainerRoles[role] && matchesRoleFilter(role, opts.Role) {
			name := getName(bus, ref.Dest, ref.Path)
			if isInterestingNode(role, name, 1, 1) && matchesFilters(role, name, opts) {
				if rect, ok := getExtents(bus, ref.Dest, ref.Path); ok && isValidExtents(rect) {
					if states, sOK := getState(bus, ref.Dest, ref.Path); !sOK || isStateVisible(states) {
						trimmed := truncateRunes(strings.TrimSpace(name), 80)
						*out = append(*out, Node{
							App:  appName,
							Role: role,
							Name: trimmed,
							X:    rect.X,
							Y:    rect.Y,
							W:    rect.W,
							H:    rect.H,
							CX:   int32(int64(rect.X) + int64(rect.W)/2),
							CY:   int32(int64(rect.Y) + int64(rect.H)/2),
						})
						if len(*out) >= opts.MaxItems {
							return
						}
					}
				}
			}
		}
	}

	if depth >= opts.MaxDepth || len(visited) >= maxVisitedNodes {
		return
	}
	children, err := getChildren(bus, ref.Dest, ref.Path)
	if err != nil {
		return
	}
	for _, ch := range children {
		if ctx.Err() != nil || len(*out) >= opts.MaxItems || len(visited) >= maxVisitedNodes {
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

func getState(bus *tray.DBusConn, dest string, path tray.ObjectPath) ([]uint32, bool) {
	msg, err := bus.Call(dest, path, "org.a11y.atspi.Accessible", "GetState", "")
	if err != nil {
		return nil, false
	}
	var states []uint32
	if err := tray.UnmarshalBody(msg.Signature, msg.Body, &states); err != nil {
		return nil, false
	}
	return states, true
}
