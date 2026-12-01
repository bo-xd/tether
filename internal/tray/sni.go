package tray

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var sniInstanceSeq atomic.Uint32

const (
	sniPath      ObjectPath = "/StatusNotifierItem"
	sniIface     string     = "org.kde.StatusNotifierItem"
	watcherDest  string     = "org.kde.StatusNotifierWatcher"
	watcherPath  ObjectPath = "/StatusNotifierWatcher"
	watcherIface string     = "org.kde.StatusNotifierWatcher"

	menuPath  ObjectPath = "/MenuBar"
	menuIface string     = "com.canonical.dbusmenu"
)

// Menu item IDs.
const (
	menuRoot        int32 = 0
	menuHeader      int32 = 1
	menuSep1        int32 = 2
	menuPauseToggle int32 = 3
	menuModeStatus  int32 = 4
	menuLastAction  int32 = 5
	menuSep2        int32 = 6
	menuPermissions int32 = 7
	menuPermExec    int32 = 71
	menuPermHypr    int32 = 72
	menuPermUinput  int32 = 73
	menuPermCDP     int32 = 74
	menuPermSep     int32 = 75
	menuPermRO      int32 = 76
	menuPermScreen  int32 = 77
	menuSep3        int32 = 8
	menuSettings    int32 = 9
	menuReload      int32 = 10
	menuSep4        int32 = 11
	menuQuit        int32 = 12
)

// State represents the live tray status and permission toggles.
type State struct {
	Paused         bool
	ReadOnly       bool
	AllowExec      bool
	AllowHypr      bool
	AllowUinput    bool
	AllowCDP       bool
	AllowScreen    bool
	LastTool       string
	LastActionTime time.Time
	WebUIURL       string
}

// Callbacks defines actions triggered from the tray icon or DBusMenu.
type Callbacks struct {
	OnTogglePause      func()
	OnTogglePermission func(perm string) // "exec", "hypr", "uinput", "cdp", "read_only"
	OnOpenSettings     func()
	OnReloadConfig     func()
	OnQuit             func()
}

// IconPixmap matches D-Bus signature (iiay) for SNI icons (ARGB32 big-endian).
type IconPixmap struct {
	Width  int32
	Height int32
	Data   []byte
}

// ToolTip matches D-Bus signature (sa(iiay)ss) for SNI ToolTip.
type ToolTip struct {
	IconName    string
	IconPixmap  []IconPixmap
	Title       string
	Description string
}

// MenuItem matches D-Bus signature (ia{sv}av) for com.canonical.dbusmenu.
type MenuItem struct {
	ID         int32
	Properties map[string]Variant
	Children   []Variant
}

// MenuItemProps matches D-Bus signature (ia{sv}).
type MenuItemProps struct {
	ID         int32
	Properties map[string]Variant
}

// MenuEvent matches D-Bus signature (isvu).
type MenuEvent struct {
	ID        int32
	EventID   string
	Data      Variant
	Timestamp uint32
}

// Tray serves org.kde.StatusNotifierItem and com.canonical.dbusmenu over D-Bus.
type Tray struct {
	conn    *DBusConn
	busName string

	mu       sync.RWMutex
	state    State
	cb       Callbacks
	revision uint32

	iconActive   []IconPixmap
	iconReadOnly []IconPixmap
	iconPaused   []IconPixmap
}

// watcherMatchRule follows the StatusNotifierWatcher's owner so the item can
// re-register after the bar/host restarts (or starts after us).
const watcherMatchRule = "type='signal',sender='org.freedesktop.DBus',interface='org.freedesktop.DBus',member='NameOwnerChanged',arg0='" + watcherDest + "'"

// menuItemRemoved matches D-Bus signature (as) entries of ItemsPropertiesUpdated: (ias).
type menuItemRemoved struct {
	ID    int32
	Names []string
}

// NewTray creates a Tray instance with pre-rendered ARGB32 icons.
func NewTray(initial State, cb Callbacks) *Tray {
	return &Tray{
		state:        initial,
		cb:           cb,
		revision:     1,
		iconActive:   []IconPixmap{{Width: 24, Height: 24, Data: renderStatusIcon(24, 0xFF, 0x10, 0xB9, 0x81, false)}}, // emerald
		iconReadOnly: []IconPixmap{{Width: 24, Height: 24, Data: renderStatusIcon(24, 0xFF, 0xF5, 0x9E, 0x0B, false)}}, // amber
		iconPaused:   []IconPixmap{{Width: 24, Height: 24, Data: renderStatusIcon(24, 0xFF, 0xEF, 0x44, 0x44, true)}},  // red + pause bars
	}
}

// Start connects to the session D-Bus, registers SNI + DBusMenu objects,
// claims a StatusNotifierItem bus name, and registers with StatusNotifierWatcher.
func (t *Tray) Start() error {
	conn, err := DialSessionBus()
	if err != nil {
		return err
	}
	if err := t.StartWithConn(conn); err != nil {
		_ = conn.Close()
		return err
	}
	return nil
}

// StartWithConn attaches the Tray to an existing DBusConn and registers with StatusNotifierWatcher.
func (t *Tray) StartWithConn(conn *DBusConn) error {
	seq := sniInstanceSeq.Add(1)
	t.mu.Lock()
	t.conn = conn
	t.busName = fmt.Sprintf("org.kde.StatusNotifierItem-%d-%d", os.Getpid(), seq)
	busName := t.busName
	t.mu.Unlock()

	conn.RegisterObject(sniPath, t.handleSNIMethod)
	conn.RegisterProperties(sniPath, sniIface, &sniPropProvider{t: t})
	conn.RegisterIntrospection(sniPath, sniIntrospectXML)

	conn.RegisterObject(menuPath, t.handleMenuMethod)
	conn.RegisterProperties(menuPath, menuIface, &menuPropProvider{t: t})
	conn.RegisterIntrospection(menuPath, menuIntrospectXML)

	const (
		nameReplyPrimaryOwner = 1
		nameReplyAlreadyOwner = 4
	)
	reply, err := conn.RequestName(busName, 0)
	if err != nil {
		return fmt.Errorf("request bus name %s: %w", busName, err)
	}
	if reply != nameReplyPrimaryOwner && reply != nameReplyAlreadyOwner {
		return fmt.Errorf("bus name %s not acquired (reply=%d)", busName, reply)
	}

	// Subscribe before the first registration attempt so no watcher start is missed.
	conn.OnSignal(t.handleBusSignal)
	if err := conn.AddMatch(watcherMatchRule); err != nil {
		fmt.Fprintf(os.Stderr, "tether tray: cannot watch for StatusNotifierWatcher restarts: %v\n", err)
	}

	// A missing watcher (bar not started yet) is not fatal: the control socket and
	// WebUI keep working, and we register as soon as a watcher appears.
	if err := t.registerWithWatcher(); err != nil {
		fmt.Fprintf(os.Stderr, "tether tray: no StatusNotifierWatcher yet (%v); will register when one appears\n", err)
	}
	return nil
}

func (t *Tray) registerWithWatcher() error {
	t.mu.RLock()
	conn, name := t.conn, t.busName
	t.mu.RUnlock()
	if conn == nil {
		return fmt.Errorf("tray not connected")
	}
	if _, err := conn.Call(watcherDest, watcherPath, watcherIface, "RegisterStatusNotifierItem", "s", name); err != nil {
		return fmt.Errorf("RegisterStatusNotifierItem: %w", err)
	}
	return nil
}

// handleBusSignal re-registers when a StatusNotifierWatcher takes ownership of its name.
// It runs on the D-Bus read loop, so the blocking Call happens on its own goroutine.
func (t *Tray) handleBusSignal(msg *DBusMessage) {
	if msg.Interface != "org.freedesktop.DBus" || msg.Member != "NameOwnerChanged" || msg.Signature != "sss" {
		return
	}
	var name, oldOwner, newOwner string
	if err := UnmarshalBody(msg.Signature, msg.Body, &name, &oldOwner, &newOwner); err != nil {
		return
	}
	if name != watcherDest || newOwner == "" {
		return
	}
	go func() { _ = t.registerWithWatcher() }()
}

// Close closes the underlying D-Bus connection.
func (t *Tray) Close() error {
	t.mu.RLock()
	conn := t.conn
	t.mu.RUnlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// Closed returns a channel that closes when the underlying D-Bus connection closes,
// or nil if the tray has no active D-Bus connection.
func (t *Tray) Closed() <-chan struct{} {
	t.mu.RLock()
	conn := t.conn
	t.mu.RUnlock()
	if conn != nil {
		return conn.Closed()
	}
	return nil
}

// UpdateState updates the tray state and emits only the D-Bus signals whose
// visible content actually changed (so an open menu is not rebuilt every tick).
func (t *Tray) UpdateState(st State) {
	t.mu.Lock()
	old := t.state
	t.state = st
	toggles := func(s State) [7]bool {
		return [7]bool{s.Paused, s.ReadOnly, s.AllowExec, s.AllowHypr, s.AllowUinput, s.AllowCDP, s.AllowScreen}
	}
	layoutChanged := toggles(old) != toggles(st)
	actionChanged := actionStatusLabel(old) != actionStatusLabel(st)
	if layoutChanged || actionChanged {
		t.revision++
	}
	rev := t.revision
	iconChanged := old.Paused != st.Paused || old.ReadOnly != st.ReadOnly
	tipChanged := modeLabel(old) != modeLabel(st) || actionChanged
	conn := t.conn
	t.mu.Unlock()

	if conn == nil {
		return
	}
	switch {
	case layoutChanged:
		_ = conn.EmitSignal(menuPath, menuIface, "LayoutUpdated", "ui", rev, int32(0))
	case actionChanged:
		// Only the "Last: ..." label moved; avoid a full layout refresh.
		updated := []MenuItemProps{{ID: menuLastAction, Properties: map[string]Variant{"label": {"s", escapeMenuLabel(actionStatusLabel(st))}}}}
		_ = conn.EmitSignal(menuPath, menuIface, "ItemsPropertiesUpdated", "a(ia{sv})a(ias)", updated, []menuItemRemoved{})
	}
	if iconChanged {
		_ = conn.EmitSignal(sniPath, sniIface, "NewIcon", "")
	}
	if tipChanged {
		_ = conn.EmitSignal(sniPath, sniIface, "NewToolTip", "")
	}
}

// State returns a snapshot of the current tray state.
func (t *Tray) State() State {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.state
}

// --- SNI Method & Property Handlers ---

func (t *Tray) handleSNIMethod(msg *DBusMessage) (string, []any, error) {
	if msg.Interface != "" && msg.Interface != sniIface {
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownInterface", Body: []any{msg.Interface}}
	}
	switch msg.Member {
	case "Activate", "SecondaryActivate":
		t.mu.RLock()
		fn := t.cb.OnTogglePause
		t.mu.RUnlock()
		if fn != nil {
			go fn()
		}
		return "", nil, nil
	case "ContextMenu", "Scroll":
		return "", nil, nil
	default:
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []any{msg.Member}}
	}
}

type sniPropProvider struct {
	t *Tray
}

func (p *sniPropProvider) GetProperty(iface, prop string) (Variant, error) {
	all, err := p.GetAllProperties(iface)
	if err != nil {
		return Variant{}, err
	}
	v, ok := all[prop]
	if !ok {
		return Variant{}, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownProperty", Body: []any{prop}}
	}
	return v, nil
}

func (p *sniPropProvider) SetProperty(iface, prop string, val Variant) error {
	return &DBusError{Name: "org.freedesktop.DBus.Error.PropertyReadOnly", Body: []any{prop}}
}

func (p *sniPropProvider) GetAllProperties(iface string) (map[string]Variant, error) {
	p.t.mu.RLock()
	st := p.t.state
	icon := p.t.currentIconLocked()
	p.t.mu.RUnlock()

	desc := modeLabel(st) + " — " + actionStatusLabel(st)
	tt := ToolTip{
		Title:       "Tether",
		Description: desc,
	}

	return map[string]Variant{
		"Category":            {"s", "ApplicationStatus"},
		"Id":                  {"s", "tether"},
		"Title":               {"s", "Tether"},
		"Status":              {"s", "Active"},
		"WindowId":            {"i", int32(0)},
		"IconName":            {"s", ""},
		"IconThemePath":       {"s", ""},
		"IconPixmap":          {"a(iiay)", icon},
		"OverlayIconName":     {"s", ""},
		"OverlayIconPixmap":   {"a(iiay)", []IconPixmap{}},
		"AttentionIconName":   {"s", ""},
		"AttentionIconPixmap": {"a(iiay)", []IconPixmap{}},
		"ToolTip":             {"(sa(iiay)ss)", tt},
		"ItemIsMenu":          {"b", false},
		"Menu":                {"o", menuPath},
	}, nil
}

func (t *Tray) currentIconLocked() []IconPixmap {
	if t.state.Paused {
		return t.iconPaused
	}
	if t.state.ReadOnly {
		return t.iconReadOnly
	}
	return t.iconActive
}

// --- DBusMenu Method & Property Handlers ---

type menuPropProvider struct {
	t *Tray
}

func (p *menuPropProvider) GetProperty(iface, prop string) (Variant, error) {
	all, err := p.GetAllProperties(iface)
	if err != nil {
		return Variant{}, err
	}
	v, ok := all[prop]
	if !ok {
		return Variant{}, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownProperty", Body: []any{prop}}
	}
	return v, nil
}

func (p *menuPropProvider) SetProperty(iface, prop string, val Variant) error {
	return &DBusError{Name: "org.freedesktop.DBus.Error.PropertyReadOnly", Body: []any{prop}}
}

func (p *menuPropProvider) GetAllProperties(iface string) (map[string]Variant, error) {
	return map[string]Variant{
		"Version":       {"u", uint32(3)},
		"TextDirection": {"s", "ltr"},
		"Status":        {"s", "normal"},
		"IconThemePath": {"as", []string{}},
	}, nil
}

func (t *Tray) handleMenuMethod(msg *DBusMessage) (string, []any, error) {
	if msg.Interface != "" && msg.Interface != menuIface {
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownInterface", Body: []any{msg.Interface}}
	}
	switch msg.Member {
	case "GetLayout":
		var parentID, recursionDepth int32
		var propNames []string
		if err := UnmarshalBody(msg.Signature, msg.Body, &parentID, &recursionDepth, &propNames); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		rev, item, ok := t.GetLayout(parentID, recursionDepth, propNames)
		if !ok {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{fmt.Sprintf("unknown menu id %d", parentID)}}
		}
		return "u(ia{sv}av)", []any{rev, item}, nil

	case "GetGroupProperties":
		var ids []int32
		var propNames []string
		if err := UnmarshalBody(msg.Signature, msg.Body, &ids, &propNames); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		res := t.GetGroupProperties(ids, propNames)
		return "a(ia{sv})", []any{res}, nil

	case "GetProperty":
		var id int32
		var name string
		if err := UnmarshalBody(msg.Signature, msg.Body, &id, &name); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		props, ok := t.itemProps(id, []string{name})
		if !ok {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{fmt.Sprintf("unknown menu id %d", id)}}
		}
		v, exists := props[name]
		if !exists {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{fmt.Sprintf("unknown property %s", name)}}
		}
		return "v", []any{v}, nil

	case "Event":
		var id int32
		var eventID string
		var data Variant
		var timestamp uint32
		if err := UnmarshalBody(msg.Signature, msg.Body, &id, &eventID, &data, &timestamp); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		if _, ok := t.itemProps(id, nil); !ok {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{fmt.Sprintf("unknown menu id %d", id)}}
		}
		t.handleMenuEvent(id, eventID)
		return "", nil, nil

	case "EventGroup":
		var events []MenuEvent
		if err := UnmarshalBody(msg.Signature, msg.Body, &events); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		idErrors := []int32{}
		for _, ev := range events {
			if _, ok := t.itemProps(ev.ID, nil); !ok {
				idErrors = append(idErrors, ev.ID)
				continue
			}
			t.handleMenuEvent(ev.ID, ev.EventID)
		}
		return "ai", []any{idErrors}, nil

	case "AboutToShow":
		var id int32
		if err := UnmarshalBody(msg.Signature, msg.Body, &id); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		if _, ok := t.itemProps(id, nil); !ok {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{fmt.Sprintf("unknown menu id %d", id)}}
		}
		t.mu.RLock()
		needUpdate := id == menuRoot && !t.state.LastActionTime.IsZero()
		t.mu.RUnlock()
		return "b", []any{needUpdate}, nil

	case "AboutToShowGroup":
		var ids []int32
		if err := UnmarshalBody(msg.Signature, msg.Body, &ids); err != nil {
			return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{err.Error()}}
		}
		t.mu.RLock()
		st := t.state
		t.mu.RUnlock()
		updates := []int32{}
		idErrors := []int32{}
		for _, id := range ids {
			if _, ok := menuItemProps(st, id, nil); !ok {
				idErrors = append(idErrors, id)
				continue
			}
			if id == menuRoot && !st.LastActionTime.IsZero() {
				updates = append(updates, id)
			}
		}
		return "aiai", []any{updates, idErrors}, nil

	default:
		return "", nil, &DBusError{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []any{msg.Member}}
	}
}

// GetLayout builds the com.canonical.dbusmenu layout tree starting at parentID.
func (t *Tray) GetLayout(parentID, recursionDepth int32, propNames []string) (uint32, MenuItem, bool) {
	t.mu.RLock()
	rev := t.revision
	st := t.state
	t.mu.RUnlock()

	node, ok := buildMenuNode(st, parentID, recursionDepth, propNames)
	return rev, node, ok
}

// GetGroupProperties returns properties for the requested menu item IDs.
func (t *Tray) GetGroupProperties(ids []int32, propNames []string) []MenuItemProps {
	t.mu.RLock()
	st := t.state
	t.mu.RUnlock()

	out := make([]MenuItemProps, 0, len(ids))
	for _, id := range ids {
		if props, ok := menuItemProps(st, id, propNames); ok {
			out = append(out, MenuItemProps{ID: id, Properties: props})
		}
	}
	return out
}

func (t *Tray) itemProps(id int32, propNames []string) (map[string]Variant, bool) {
	t.mu.RLock()
	st := t.state
	t.mu.RUnlock()
	return menuItemProps(st, id, propNames)
}

func (t *Tray) handleMenuEvent(id int32, eventID string) {
	if eventID != "clicked" {
		return
	}
	t.mu.RLock()
	cb := t.cb
	st := t.state
	t.mu.RUnlock()

	switch id {
	case menuPauseToggle:
		if cb.OnTogglePause != nil {
			go cb.OnTogglePause()
		}
	case menuPermExec:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("exec")
		}
	case menuPermHypr:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("hypr")
		}
	case menuPermUinput:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("uinput")
		}
	case menuPermCDP:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("cdp")
		}
	case menuPermScreen:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("screen")
		}
	case menuPermRO:
		if cb.OnTogglePermission != nil {
			go cb.OnTogglePermission("read_only")
		}
	case menuSettings:
		if cb.OnOpenSettings != nil {
			go cb.OnOpenSettings()
		} else {
			go openSettingsFallback(st.WebUIURL)
		}
	case menuReload:
		if cb.OnReloadConfig != nil {
			go cb.OnReloadConfig()
		}
	case menuQuit:
		if cb.OnQuit != nil {
			go cb.OnQuit()
		}
	}
}

func startAndReap(name string, args ...string) bool {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return false
	}
	go func() {
		_ = cmd.Wait()
	}()
	return true
}

func openSettingsFallback(webUIURL string) {
	if webUIURL != "" && startAndReap("xdg-open", webUIURL) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	cfgPath := filepath.Join(home, ".config", "tether", "config.json")
	if editor := os.Getenv("EDITOR"); editor != "" {
		if f := strings.Fields(editor); len(f) > 0 {
			startAndReap(f[0], append(f[1:], cfgPath)...)
			return
		}
	}
	startAndReap("xdg-open", cfgPath)
}

// --- Menu Tree Construction ---

func menuChildrenIDs(id int32) []int32 {
	switch id {
	case menuRoot:
		return []int32{
			menuHeader,
			menuSep1,
			menuPauseToggle,
			menuModeStatus,
			menuLastAction,
			menuSep2,
			menuPermissions,
			menuSep3,
			menuSettings,
			menuReload,
			menuSep4,
			menuQuit,
		}
	case menuPermissions:
		return []int32{
			menuPermExec,
			menuPermHypr,
			menuPermUinput,
			menuPermCDP,
			menuPermScreen,
			menuPermSep,
			menuPermRO,
		}
	default:
		return nil
	}
}

func buildMenuNode(st State, id, depth int32, propNames []string) (MenuItem, bool) {
	props, ok := menuItemProps(st, id, propNames)
	if !ok {
		return MenuItem{}, false
	}
	item := MenuItem{
		ID:         id,
		Properties: props,
		Children:   []Variant{},
	}
	if depth == 0 {
		return item, true
	}
	nextDepth := depth
	if depth > 0 {
		nextDepth = depth - 1
	}
	for _, cid := range menuChildrenIDs(id) {
		child, ok := buildMenuNode(st, cid, nextDepth, propNames)
		if ok {
			item.Children = append(item.Children, Variant{Sig: "(ia{sv}av)", Value: child})
		}
	}
	return item, true
}

func menuItemProps(st State, id int32, propNames []string) (map[string]Variant, bool) {
	var all map[string]Variant
	switch id {
	case menuRoot:
		all = map[string]Variant{
			"children-display": {"s", "submenu"},
		}
	case menuHeader:
		all = map[string]Variant{
			"label":   {"s", "tether"},
			"enabled": {"b", false},
			"visible": {"b", true},
		}
	case menuSep1, menuSep2, menuSep3, menuSep4, menuPermSep:
		all = map[string]Variant{
			"type":    {"s", "separator"},
			"visible": {"b", true},
		}
	case menuPauseToggle:
		label := "Pause Tether"
		if st.Paused {
			label = "Resume Tether"
		}
		all = map[string]Variant{
			"label":   {"s", label},
			"enabled": {"b", true},
			"visible": {"b", true},
		}
	case menuModeStatus:
		all = map[string]Variant{
			"label":   {"s", modeLabel(st)},
			"enabled": {"b", false},
			"visible": {"b", true},
		}
	case menuLastAction:
		all = map[string]Variant{
			"label":   {"s", escapeMenuLabel(actionStatusLabel(st))},
			"enabled": {"b", false},
			"visible": {"b", true},
		}
	case menuPermissions:
		all = map[string]Variant{
			"label":            {"s", "Permissions"},
			"enabled":          {"b", true},
			"visible":          {"b", true},
			"children-display": {"s", "submenu"},
		}
	case menuPermExec:
		all = checkmarkProps("Allow Exec", st.AllowExec)
	case menuPermHypr:
		all = checkmarkProps("Allow Hyprland", st.AllowHypr)
	case menuPermUinput:
		all = checkmarkProps("Allow Input (uinput)", st.AllowUinput)
	case menuPermCDP:
		all = checkmarkProps("Allow Browser (CDP)", st.AllowCDP)
	case menuPermScreen:
		all = checkmarkProps("Allow Screen Capture", st.AllowScreen)
	case menuPermRO:
		all = checkmarkProps("Read-Only Mode", st.ReadOnly)
	case menuSettings:
		all = map[string]Variant{
			"label":   {"s", "Settings..."},
			"enabled": {"b", true},
			"visible": {"b", true},
		}
	case menuReload:
		all = map[string]Variant{
			"label":   {"s", "Reload Config"},
			"enabled": {"b", true},
			"visible": {"b", true},
		}
	case menuQuit:
		all = map[string]Variant{
			"label":   {"s", "Quit"},
			"enabled": {"b", true},
			"visible": {"b", true},
		}
	default:
		return nil, false
	}

	if len(propNames) == 0 {
		return all, true
	}
	filtered := make(map[string]Variant, len(propNames))
	for _, k := range propNames {
		if v, exists := all[k]; exists {
			filtered[k] = v
		}
	}
	return filtered, true
}

func checkmarkProps(label string, checked bool) map[string]Variant {
	state := int32(0)
	if checked {
		state = 1
	}
	return map[string]Variant{
		"label":        {"s", label},
		"enabled":      {"b", true},
		"visible":      {"b", true},
		"toggle-type":  {"s", "checkmark"},
		"toggle-state": {"i", state},
	}
}

func modeLabel(st State) string {
	if st.Paused {
		return "Paused"
	}
	if st.ReadOnly {
		return "Mode: Read-Only"
	}
	return "Mode: Full Control"
}

func actionStatusLabel(st State) string {
	tool := strings.ReplaceAll(strings.TrimSpace(st.LastTool), "\x00", "")
	if tool == "" || st.LastActionTime.IsZero() {
		return "Status: Idle"
	}
	return fmt.Sprintf("Last: %s (%s)", tool, formatAge(time.Since(st.LastActionTime)))
}

// escapeMenuLabel doubles underscores so com.canonical.dbusmenu hosts do not
// consume underscores in tool names (e.g. "hypr_clients") as mnemonics.
func escapeMenuLabel(s string) string {
	return strings.ReplaceAll(s, "_", "__")
}

// formatAge renders a coarse "N ago" so the tray label (and the signals it
// triggers) changes every few seconds at most, not on every refresh tick.
func formatAge(age time.Duration) string {
	switch {
	case age < 5*time.Second:
		return "just now"
	case age < time.Minute:
		return fmt.Sprintf("%ds ago", int(age/(5*time.Second))*5)
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", int(age/time.Minute))
	default:
		return fmt.Sprintf("%dh ago", int(age/time.Hour))
	}
}

// --- Embedded ARGB32 Icon Renderer ---

// renderStatusIcon draws a crisp anti-aliased circle badge (ARGB32 big-endian).
func renderStatusIcon(size int, a, r, g, b byte, pausedBars bool) []byte {
	buf := make([]byte, size*size*4)
	cx := float64(size-1) / 2.0
	cy := float64(size-1) / 2.0
	outerR := float64(size) * 0.42
	innerR := float64(size) * 0.24

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			dist := math.Hypot(dx, dy)

			// Outer circle with 1px anti-aliasing.
			alpha := clamp01(outerR + 0.5 - dist)
			if alpha <= 0 {
				continue
			}

			pr, pg, pb := r, g, b
			if pausedBars {
				// Draw two white vertical pause bars inside the circle.
				inLeftBar := dx >= -3.5 && dx <= -1.2 && math.Abs(dy) <= 4.0
				inRightBar := dx >= 1.2 && dx <= 3.5 && math.Abs(dy) <= 4.0
				if inLeftBar || inRightBar {
					pr, pg, pb = 0xFF, 0xFF, 0xFF
				}
			} else if dist <= innerR && dist >= innerR-1.8 {
				// Crisp white inner ring.
				pr, pg, pb = 0xFF, 0xFF, 0xFF
			}

			pa := byte(float64(a) * alpha)
			idx := (y*size + x) * 4
			buf[idx+0] = pa
			buf[idx+1] = pr
			buf[idx+2] = pg
			buf[idx+3] = pb
		}
	}
	return buf
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

const sniIntrospectXML = `<!DOCTYPE node PUBLIC "-//freedesktop//DTD D-BUS Object Introspection 1.0//EN"
"http://www.freedesktop.org/standards/dbus/1.0/introspect.dtd">
<node>
  <interface name="org.kde.StatusNotifierItem">
    <property name="Category" type="s" access="read"/>
    <property name="Id" type="s" access="read"/>
    <property name="Title" type="s" access="read"/>
    <property name="Status" type="s" access="read"/>
    <property name="WindowId" type="i" access="read"/>
    <property name="IconName" type="s" access="read"/>
    <property name="IconThemePath" type="s" access="read"/>
    <property name="IconPixmap" type="a(iiay)" access="read"/>
    <property name="OverlayIconName" type="s" access="read"/>
    <property name="OverlayIconPixmap" type="a(iiay)" access="read"/>
    <property name="AttentionIconName" type="s" access="read"/>
    <property name="AttentionIconPixmap" type="a(iiay)" access="read"/>
    <property name="ToolTip" type="(sa(iiay)ss)" access="read"/>
    <property name="ItemIsMenu" type="b" access="read"/>
    <property name="Menu" type="o" access="read"/>
    <method name="Activate">
      <arg name="x" type="i" direction="in"/>
      <arg name="y" type="i" direction="in"/>
    </method>
    <method name="SecondaryActivate">
      <arg name="x" type="i" direction="in"/>
      <arg name="y" type="i" direction="in"/>
    </method>
    <method name="ContextMenu">
      <arg name="x" type="i" direction="in"/>
      <arg name="y" type="i" direction="in"/>
    </method>
    <method name="Scroll">
      <arg name="delta" type="i" direction="in"/>
      <arg name="orientation" type="s" direction="in"/>
    </method>
    <signal name="NewTitle"/>
    <signal name="NewIcon"/>
    <signal name="NewToolTip"/>
    <signal name="NewStatus">
      <arg name="status" type="s"/>
    </signal>
  </interface>
</node>`

const menuIntrospectXML = `<!DOCTYPE node PUBLIC "-//freedesktop//DTD D-BUS Object Introspection 1.0//EN"
"http://www.freedesktop.org/standards/dbus/1.0/introspect.dtd">
<node>
  <interface name="com.canonical.dbusmenu">
    <property name="Version" type="u" access="read"/>
    <property name="TextDirection" type="s" access="read"/>
    <property name="Status" type="s" access="read"/>
    <property name="IconThemePath" type="as" access="read"/>
    <method name="GetLayout">
      <arg name="parentId" type="i" direction="in"/>
      <arg name="recursionDepth" type="i" direction="in"/>
      <arg name="propertyNames" type="as" direction="in"/>
      <arg name="revision" type="u" direction="out"/>
      <arg name="layout" type="(ia{sv}av)" direction="out"/>
    </method>
    <method name="GetGroupProperties">
      <arg name="ids" type="ai" direction="in"/>
      <arg name="propertyNames" type="as" direction="in"/>
      <arg name="properties" type="a(ia{sv})" direction="out"/>
    </method>
    <method name="GetProperty">
      <arg name="id" type="i" direction="in"/>
      <arg name="name" type="s" direction="in"/>
      <arg name="value" type="v" direction="out"/>
    </method>
    <method name="Event">
      <arg name="id" type="i" direction="in"/>
      <arg name="eventId" type="s" direction="in"/>
      <arg name="data" type="v" direction="in"/>
      <arg name="timestamp" type="u" direction="in"/>
    </method>
    <method name="EventGroup">
      <arg name="events" type="a(isvu)" direction="in"/>
      <arg name="idErrors" type="ai" direction="out"/>
    </method>
    <method name="AboutToShow">
      <arg name="id" type="i" direction="in"/>
      <arg name="needUpdate" type="b" direction="out"/>
    </method>
    <method name="AboutToShowGroup">
      <arg name="ids" type="ai" direction="in"/>
      <arg name="updatesNeeded" type="ai" direction="out"/>
      <arg name="idErrors" type="ai" direction="out"/>
    </method>
    <signal name="LayoutUpdated">
      <arg name="revision" type="u"/>
      <arg name="parent" type="i"/>
    </signal>
    <signal name="ItemsPropertiesUpdated">
      <arg name="updatedProps" type="a(ia{sv})"/>
      <arg name="removedProps" type="a(ias)"/>
    </signal>
  </interface>
</node>`
