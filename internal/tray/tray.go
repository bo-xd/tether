package tray

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tether/internal/hypr"
	"tether/internal/overlay"
	"tether/internal/policy"
	"tether/internal/uinput"
)

// DefaultSocketPath returns $XDG_RUNTIME_DIR/tether.sock (or /tmp/tether-<uid>.sock).
func DefaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "tether.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("tether-%d.sock", os.Getuid()))
}

// Options configures RunWithOptions (mostly for testing).
type Options struct {
	ConfigPath string
	SocketPath string
	SkipDBus   bool
}

// Run starts the system tray, local WebUI, policy SIGHUP watcher, and control Unix socket,
// blocking until ctx is canceled or Quit is clicked in the tray menu.
func Run(ctx context.Context) error {
	return RunWithOptions(ctx, Options{})
}

// RunWithOptions runs the tray daemon with custom paths/options.
func RunWithOptions(ctx context.Context, opts Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	mgr, err := policy.LoadOrCreate(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("tray: load policy: %w", err)
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	mgr.StartSIGHUPHandler(stopCh)

	var (
		mu             sync.RWMutex
		lastTool       string
		lastActionTime time.Time
		sni            *Tray
		webUI          *WebUI
	)

	// syncMu keeps concurrent callers (tray clicks, WebUI, socket, ticker) from
	// applying an older config snapshot after a newer one.
	var syncMu sync.Mutex
	syncTray := func() {
		syncMu.Lock()
		defer syncMu.Unlock()
		cfg := mgr.Config()
		mu.RLock()
		lt := lastTool
		lat := lastActionTime
		t := sni
		w := webUI
		mu.RUnlock()

		if w != nil {
			w.PublishState()
		}
		if t == nil {
			return
		}
		var webURL string
		if w != nil {
			webURL = w.URL()
		}
		t.UpdateState(State{
			Paused:         cfg.Paused,
			ReadOnly:       cfg.ReadOnly,
			AllowExec:      cfg.AllowExec,
			AllowHypr:      cfg.AllowHypr,
			AllowUinput:    cfg.AllowUinput,
			AllowCDP:       cfg.AllowCDP,
			AllowScreen:    cfg.AllowScreen,
			LastTool:       lt,
			LastActionTime: lat,
			WebUIURL:       webURL,
		})
	}

	webUI, err = NewWebUI(mgr, syncTray)
	if err != nil {
		return err
	}
	if err := webUI.Start(); err != nil {
		return err
	}
	defer webUI.Close()

	cfg := mgr.Config()
	newSNI := NewTray(State{
		Paused:      cfg.Paused,
		ReadOnly:    cfg.ReadOnly,
		AllowExec:   cfg.AllowExec,
		AllowHypr:   cfg.AllowHypr,
		AllowUinput: cfg.AllowUinput,
		AllowCDP:    cfg.AllowCDP,
		AllowScreen: cfg.AllowScreen,
		WebUIURL:    webUI.URL(),
	}, Callbacks{
		OnTogglePause: func() {
			_ = mgr.Update(func(c *policy.Config) {
				c.Paused = !c.Paused
			})
			syncTray()
		},
		OnTogglePermission: func(perm string) {
			_ = mgr.Update(func(c *policy.Config) {
				switch perm {
				case "exec":
					c.AllowExec = !c.AllowExec
				case "hypr":
					c.AllowHypr = !c.AllowHypr
				case "uinput":
					c.AllowUinput = !c.AllowUinput
				case "cdp":
					c.AllowCDP = !c.AllowCDP
				case "screen":
					c.AllowScreen = !c.AllowScreen
				case "read_only":
					c.ReadOnly = !c.ReadOnly
				}
			})
			syncTray()
		},
		OnOpenSettings: func() {
			openSettingsFallback(webUI.URL())
		},
		OnReloadConfig: func() {
			_ = mgr.Reload()
			syncTray()
		},
		OnQuit: func() {
			cancel()
		},
	})
	mu.Lock()
	sni = newSNI
	mu.Unlock()

	if !opts.SkipDBus {
		if err := sni.Start(); err != nil {
			return fmt.Errorf("tray: start dbus sni: %w", err)
		}
		defer sni.Close()
	}

	sockPath := opts.SocketPath
	if sockPath == "" {
		sockPath = DefaultSocketPath()
	}
	ctrl, err := StartControlServer(sockPath, mgr, func(tool string, ts time.Time) {
		mu.Lock()
		lastTool = tool
		lastActionTime = ts
		mu.Unlock()
		syncTray()
	}, syncTray)
	if err != nil {
		return err
	}
	ctrl.SetOnAuditEntry(webUI.PublishAudit)
	defer ctrl.Close()

	// Periodically refresh config mtime (and SIGHUP reloads) and "Last: <tool> (<age>)" readout.
	// UpdateState only emits D-Bus signals when visible fields actually change.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	dbusClosed := sni.Closed()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-dbusClosed:
			return errors.New("tray: dbus session connection closed")
		case <-ticker.C:
			_, _ = mgr.ReloadIfChanged()
			syncTray()
		}
	}
}

// --- Unix Control Socket Server (newline-delimited JSON RPC) ---

// InputRequest describes a virtual input action forwarded over tether.sock.
type InputRequest struct {
	Kind         string                `json:"kind"` // "type", "key", "move", "move-abs", "click", "click-at", "scroll"
	Text         string                `json:"text,omitempty"`
	DelayMs      *int                  `json:"delay_ms,omitempty"`
	Combo        string                `json:"combo,omitempty"`
	DX           int32                 `json:"dx,omitempty"`
	DY           int32                 `json:"dy,omitempty"`
	X            int32                 `json:"x,omitempty"`
	Y            int32                 `json:"y,omitempty"`
	X2           int32                 `json:"x2,omitempty"`
	Y2           int32                 `json:"y2,omitempty"`
	ScreenW      int32                 `json:"screen_w,omitempty"`
	ScreenH      int32                 `json:"screen_h,omitempty"`
	Button       string                `json:"button,omitempty"`
	Delta        int32                 `json:"delta,omitempty"`
	Steps        []uinput.SequenceStep `json:"steps,omitempty"`
	ActiveWindow bool                  `json:"active_window,omitempty"`
	ExpectWindow string                `json:"expect_window,omitempty"`
	Speed        float64               `json:"speed,omitempty"`
	Fast         bool                  `json:"fast,omitempty"`
	DryRun       bool                  `json:"dry_run,omitempty"`
}

// ControlRequest is a single newline-delimited JSON RPC request on tether.sock.
type ControlRequest struct {
	Op      string        `json:"op"` // "get_state", "status", "pause", "resume", "record_audit", "reload", "input"
	Tool    string        `json:"tool,omitempty"`
	Action  string        `json:"action,omitempty"`
	Allowed bool          `json:"allowed,omitempty"`
	Reason  string        `json:"reason,omitempty"`
	Input   *InputRequest `json:"input,omitempty"`
}

// ControlResponse is the JSON RPC reply on tether.sock.
type ControlResponse struct {
	OK     bool           `json:"ok"`
	Error  string         `json:"error,omitempty"`
	Config *policy.Config `json:"config,omitempty"`
}

// ControlServer serves newline-delimited JSON RPC over a Unix domain socket.
type ControlServer struct {
	path     string
	ln       net.Listener
	mgr          *policy.Manager
	onAudit      func(tool string, ts time.Time)
	onReload     func()
	auditCbMu    sync.RWMutex
	onAuditEntry func(policy.AuditEntry)

	kbdMu     sync.Mutex
	ptrMu     sync.Mutex
	closed    atomic.Bool
	kbdDev    *uinput.Device
	ptrDev    *uinput.Device
	cursorOv  *overlay.Cursor
	cursorTry bool

	closeOnce sync.Once
	connMu    sync.Mutex
	conns     map[net.Conn]struct{}
}

const (
	// controlIdleTimeout drops control connections that stay silent between requests.
	controlIdleTimeout  = 10 * time.Minute
	controlWriteTimeout = 10 * time.Second
)

// InputLane classifies an input request into "kbd", "ptr", or "both" so
// keyboard typing and pointer movement can run concurrently when allowed.
func InputLane(kind string) string {
	switch kind {
	case "type", "key":
		return "kbd"
	case "move", "move-abs", "click", "click-at", "scroll":
		return "ptr"
	default:
		return "both"
	}
}

// StartControlServer binds a Unix socket at path (removing any stale socket file).
func StartControlServer(path string, mgr *policy.Manager, onAudit func(tool string, ts time.Time), onReload func()) (*ControlServer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("control socket mkdir: %w", err)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("control socket path %s exists and is not a socket", path)
		}
		// Refuse to hijack a live daemon's socket; only reclaim stale ones.
		if c, err := net.DialTimeout("unix", path, 500*time.Millisecond); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("control socket %s is already in use (is another tether tray running?)", path)
		}
		_ = os.Remove(path)
	}
	// Create the socket 0600 from the start instead of chmod-ing after the fact.
	oldMask := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(oldMask)
	if err != nil {
		return nil, fmt.Errorf("control socket listen %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)

	cs := &ControlServer{
		path:     path,
		ln:       ln,
		mgr:      mgr,
		onAudit:  onAudit,
		onReload: onReload,
		conns:    make(map[net.Conn]struct{}),
	}
	go cs.serve()
	return cs, nil
}

// Close closes the socket listener and any open connections, removes the socket
// file, aborts in-flight input actions, and closes persistent uinput devices.
// It is safe to call more than once.
func (cs *ControlServer) Close() error {
	var err error
	cs.closeOnce.Do(func() {
		cs.closed.Store(true) // in-flight input actions poll this via AbortCheck
		err = cs.ln.Close()
		_ = os.Remove(cs.path)
		cs.connMu.Lock()
		for c := range cs.conns {
			_ = c.Close()
		}
		cs.connMu.Unlock()
	})

	cs.kbdMu.Lock()
	cs.ptrMu.Lock()
	if cs.kbdDev != nil {
		_ = cs.kbdDev.Close()
		cs.kbdDev = nil
	}
	if cs.ptrDev != nil {
		_ = cs.ptrDev.Close()
		cs.ptrDev = nil
	}
	if cs.cursorOv != nil {
		_ = cs.cursorOv.Close()
		cs.cursorOv = nil
	}
	cs.ptrMu.Unlock()
	cs.kbdMu.Unlock()
	return err
}

func (cs *ControlServer) serve() {
	var delay time.Duration
	for {
		conn, err := cs.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || cs.closed.Load() {
				return
			}
			// Transient failure (e.g. EMFILE): back off instead of spinning.
			if delay == 0 {
				delay = 5 * time.Millisecond
			} else if delay *= 2; delay > time.Second {
				delay = time.Second
			}
			time.Sleep(delay)
			continue
		}
		delay = 0
		go cs.handleConn(conn)
	}
}

func (cs *ControlServer) track(conn net.Conn) bool {
	cs.connMu.Lock()
	defer cs.connMu.Unlock()
	if cs.closed.Load() {
		return false
	}
	cs.conns[conn] = struct{}{}
	return true
}

func (cs *ControlServer) untrack(conn net.Conn) {
	cs.connMu.Lock()
	delete(cs.conns, conn)
	cs.connMu.Unlock()
}

func (cs *ControlServer) handleConn(conn net.Conn) {
	defer conn.Close()
	if !cs.track(conn) {
		return
	}
	defer cs.untrack(conn)

	reply := func(resp ControlResponse) bool {
		out, _ := json.Marshal(resp)
		out = append(out, '\n')
		_ = conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
		_, err := conn.Write(out)
		return err == nil
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(controlIdleTimeout))
		if !scanner.Scan() {
			break
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req ControlRequest
		var resp ControlResponse
		if err := json.Unmarshal(line, &req); err != nil {
			resp = ControlResponse{OK: false, Error: "invalid request: " + err.Error()}
		} else {
			resp = cs.safeDispatch(req)
		}
		if !reply(resp) {
			return
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		reply(ControlResponse{OK: false, Error: "request too large (max 256 KiB per line)"})
	}
}

// safeDispatch keeps a panic in one request from crashing the whole daemon.
func (cs *ControlServer) safeDispatch(req ControlRequest) (resp ControlResponse) {
	defer func() {
		if r := recover(); r != nil {
			resp = ControlResponse{OK: false, Error: fmt.Sprintf("internal error: %v", r)}
		}
	}()
	return cs.dispatch(req)
}

// SetOnAuditEntry registers a callback invoked with the full AuditEntry whenever
// an audit event is recorded via the control server.
func (cs *ControlServer) SetOnAuditEntry(fn func(policy.AuditEntry)) {
	cs.auditCbMu.Lock()
	cs.onAuditEntry = fn
	cs.auditCbMu.Unlock()
}

func (cs *ControlServer) emitAuditEntry(entry policy.AuditEntry) {
	cs.auditCbMu.RLock()
	fn := cs.onAuditEntry
	cs.auditCbMu.RUnlock()
	if fn != nil {
		fn(entry)
	}
}

func (cs *ControlServer) dispatch(req ControlRequest) ControlResponse {
	switch req.Op {
	case "get_state", "status":
		if cs.mgr == nil {
			return ControlResponse{OK: false, Error: "policy manager unavailable"}
		}
		cfg := cs.mgr.Config()
		return ControlResponse{OK: true, Config: &cfg}

	case "pause":
		return cs.setPaused(true)

	case "resume":
		return cs.setPaused(false)

	case "record_audit":
		cs.mgr.RecordAudit(req.Tool, req.Action, req.Allowed, req.Reason)
		now := time.Now()
		if cs.onAudit != nil {
			cs.onAudit(req.Tool, now)
		}
		cs.emitAuditEntry(policy.AuditEntry{
			Timestamp: now.UTC(),
			Tool:      req.Tool,
			Action:    req.Action,
			Allowed:   req.Allowed,
			Reason:    req.Reason,
		})
		return ControlResponse{OK: true}

	case "reload":
		if err := cs.mgr.Reload(); err != nil {
			return ControlResponse{OK: false, Error: err.Error()}
		}
		if cs.onReload != nil {
			cs.onReload()
		}
		cfg := cs.mgr.Config()
		return ControlResponse{OK: true, Config: &cfg}

	case "input":
		return cs.handleInput(req.Input)

	default:
		return ControlResponse{OK: false, Error: fmt.Sprintf("unknown op %q", req.Op)}
	}
}

func (cs *ControlServer) setPaused(paused bool) ControlResponse {
	if cs.mgr == nil {
		return ControlResponse{OK: false, Error: "policy manager unavailable"}
	}
	if err := cs.mgr.Update(func(c *policy.Config) {
		c.Paused = paused
	}); err != nil {
		return ControlResponse{OK: false, Error: err.Error()}
	}
	if cs.onReload != nil {
		cs.onReload()
	}
	cfg := cs.mgr.Config()
	return ControlResponse{OK: true, Config: &cfg}
}

func (cs *ControlServer) recordInputAudit(action string, allowed bool, reason string) {
	if cs.mgr != nil {
		cs.mgr.RecordAudit("uinput", action, allowed, reason)
	}
	now := time.Now()
	if cs.onAudit != nil {
		cs.onAudit("uinput", now)
	}
	cs.emitAuditEntry(policy.AuditEntry{
		Timestamp: now.UTC(),
		Tool:      "uinput",
		Action:    action,
		Allowed:   allowed,
		Reason:    reason,
	})
}

func (cs *ControlServer) handleInput(req *InputRequest) ControlResponse {
	if req == nil || req.Kind == "" {
		return ControlResponse{OK: false, Error: "input: missing action"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if cs.mgr != nil {
		if err := cs.mgr.CheckUinput(req.Kind); err != nil {
			cs.recordInputAudit(req.Kind, false, err.Error())
			return ControlResponse{OK: false, Error: err.Error()}
		}
		if hc, err := hypr.NewClient(); err == nil {
			if raw, err := hc.ActiveWindow(ctx); err == nil {
				var win struct {
					Class string `json:"class"`
					Title string `json:"title"`
				}
				if json.Unmarshal(raw, &win) == nil && cs.mgr.IsWindowDenied(win.Class, win.Title) {
					err := fmt.Errorf("policy denied: active window %q is restricted", win.Class)
					cs.recordInputAudit(req.Kind, false, err.Error())
					return ControlResponse{OK: false, Error: err.Error()}
				}
			}
		}
	}

	if !req.DryRun && req.ExpectWindow != "" {
		hc, err := hypr.NewClient()
		if err != nil {
			cs.recordInputAudit(req.Kind, false, err.Error())
			return ControlResponse{OK: false, Error: err.Error()}
		}
		if err := hc.CheckActiveWindowMatches(ctx, req.ExpectWindow); err != nil {
			cs.recordInputAudit(req.Kind, false, err.Error())
			return ControlResponse{OK: false, Error: err.Error()}
		}
	}

	concurrent := true
	inputSpeed := 1.0
	if cs.mgr != nil {
		cfg := cs.mgr.Config()
		concurrent = cfg.AllowConcurrent
		if cfg.InputSpeed > 0 {
			inputSpeed = cfg.InputSpeed
		}
	}

	lane := InputLane(req.Kind)
	if !concurrent {
		lane = "both"
	}

	var devPtr **uinput.Device
	var devName string
	switch lane {
	case "kbd":
		cs.kbdMu.Lock()
		defer cs.kbdMu.Unlock()
		devPtr = &cs.kbdDev
		devName = "tether-tray-kbd"
	case "ptr":
		cs.ptrMu.Lock()
		defer cs.ptrMu.Unlock()
		devPtr = &cs.ptrDev
		devName = "tether-tray-ptr"
	default:
		cs.kbdMu.Lock()
		cs.ptrMu.Lock()
		defer cs.ptrMu.Unlock()
		defer cs.kbdMu.Unlock()
		devPtr = &cs.ptrDev
		devName = "tether-tray-ptr"
	}

	if cs.closed.Load() {
		return ControlResponse{OK: false, Error: "control server closed"}
	}

	if *devPtr != nil && (*devPtr).DryRun != req.DryRun {
		_ = (*devPtr).Close()
		*devPtr = nil
	}

	if *devPtr == nil {
		d, err := uinput.OpenVirtualDevice(devName, req.DryRun)
		if err != nil {
			cs.recordInputAudit(req.Kind, false, err.Error())
			return ControlResponse{OK: false, Error: err.Error()}
		}
		*devPtr = d
	}
	dev := *devPtr
	dev.Speed = inputSpeed
	kind, checkPolicy := req.Kind, cs.mgr != nil && !req.DryRun
	dev.AbortCheck = func() error {
		if cs.closed.Load() {
			return errors.New("control server closed")
		}
		if checkPolicy {
			return cs.mgr.CheckUinput(kind)
		}
		return nil
	}

	if !req.DryRun && lane != "kbd" {
		if !cs.cursorTry {
			cs.cursorTry = true
			if ov, oerr := overlay.Connect(); oerr == nil {
				cs.cursorOv = ov
			}
		}
		var minX, minY, monX, monY int32
		if hc, err := hypr.NewClient(); err == nil {
			if gx, gy, _, _, gerr := hc.DesktopGeometry(ctx); gerr == nil {
				minX, minY = gx, gy
			}
			monX, monY = FocusedMonitorOrigin(ctx, hc)
			if cx, cy, err := hc.CursorPos(ctx); err == nil {
				cx -= minX
				cy -= minY
				dev.SetCursorPos(cx, cy)
			}
		}
		AttachCursorOverlay(dev, cs.cursorOv, minX, minY, monX, monY)
	}

	if err := ResolveInputOffsets(ctx, req); err != nil {
		cs.recordInputAudit(req.Kind, false, err.Error())
		return ControlResponse{OK: false, Error: err.Error()}
	}

	if err := cs.executeInputWithPolicy(dev, *req); err != nil {
		cs.recordInputAudit(req.Kind, false, err.Error())
		return ControlResponse{OK: false, Error: err.Error()}
	}

	cs.recordInputAudit(req.Kind, true, "")
	return ControlResponse{OK: true}
}

func (cs *ControlServer) executeInputWithPolicy(dev *uinput.Device, req InputRequest) error {
	if req.Kind != "sequence" || req.DryRun || cs.mgr == nil {
		return ExecuteInput(dev, req)
	}
	prevSpeed := dev.Speed
	if req.Speed > 0 {
		dev.Speed = req.Speed
	}
	defer func() { dev.Speed = prevSpeed }()

	hc, hcErr := hypr.NewClient()
	if hcErr != nil && req.ExpectWindow != "" {
		return hcErr
	}
	return dev.ExecuteSequenceWithGuard(req.Steps, func(_ int, _ uinput.SequenceStep) error {
		if err := dev.AbortCheck(); err != nil {
			return err
		}
		if hc == nil {
			return nil
		}
		gctx, gcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer gcancel()
		if raw, err := hc.ActiveWindow(gctx); err == nil {
			var win struct {
				Class string `json:"class"`
				Title string `json:"title"`
			}
			if json.Unmarshal(raw, &win) == nil && cs.mgr.IsWindowDenied(win.Class, win.Title) {
				return fmt.Errorf("policy denied: active window %q is restricted", win.Class)
			}
		}
		if req.ExpectWindow != "" {
			return hc.CheckActiveWindowMatches(gctx, req.ExpectWindow)
		}
		return nil
	})
}

// ResolveInputOffsets applies active-window origin offsets and auto-resolves
// multi-monitor desktop bounds for move-abs, click-at, and sequence steps.
func ResolveInputOffsets(ctx context.Context, req *InputRequest) error {
	if req == nil || req.DryRun {
		return nil
	}
	needWin := req.ActiveWindow
	needBounds := (req.Kind == "move-abs" || req.Kind == "click-at") && (req.ActiveWindow || req.ScreenW <= 0 || req.ScreenH <= 0)
	for _, s := range req.Steps {
		act := strings.ToLower(strings.TrimSpace(s.Action))
		if act == "move_abs" || act == "click_at" {
			if s.ActiveWindow {
				needWin = true
			}
			if req.ActiveWindow || s.ActiveWindow || s.ScreenW <= 0 || s.ScreenH <= 0 {
				needBounds = true
			}
		}
	}
	if !needWin && !needBounds {
		return nil
	}
	hc, err := hypr.NewClient()
	if err != nil {
		return err
	}
	var ox, oy int32
	if needWin {
		ox, oy, err = hc.ActiveWindowOffset(ctx)
		if err != nil {
			return err
		}
	}
	var minX, minY, bw, bh int32
	if needBounds {
		minX, minY, bw, bh, err = hc.DesktopGeometry(ctx)
		if err != nil {
			return err
		}
	}
	reqUsesDesktop := (req.Kind == "move-abs" || req.Kind == "click-at" || req.Kind == "drag") && (req.ActiveWindow || req.ScreenW <= 0 || req.ScreenH <= 0)
	if req.Kind == "move-abs" || req.Kind == "click-at" || req.Kind == "drag" {
		if req.ActiveWindow {
			req.X += ox
			req.Y += oy
			if req.Kind == "drag" {
				req.X2 += ox
				req.Y2 += oy
			}
			req.ScreenW = bw
			req.ScreenH = bh
		} else {
			if req.ScreenW <= 0 {
				req.ScreenW = bw
			}
			if req.ScreenH <= 0 {
				req.ScreenH = bh
			}
		}
		if reqUsesDesktop {
			req.X -= minX
			req.Y -= minY
			if req.Kind == "drag" {
				req.X2 -= minX
				req.Y2 -= minY
			}
		}
	}
	for i := range req.Steps {
		s := &req.Steps[i]
		act := strings.ToLower(strings.TrimSpace(s.Action))
		if act != "move_abs" && act != "click_at" {
			continue
		}
		stepUsesDesktop := req.ActiveWindow || s.ActiveWindow || s.ScreenW <= 0 || s.ScreenH <= 0
		if req.ActiveWindow || s.ActiveWindow {
			s.X += ox
			s.Y += oy
			s.ScreenW = bw
			s.ScreenH = bh
		} else {
			if s.ScreenW <= 0 {
				s.ScreenW = bw
			}
			if s.ScreenH <= 0 {
				s.ScreenH = bh
			}
		}
		if stepUsesDesktop {
			s.X -= minX
			s.Y -= minY
		}
	}
	return nil
}

// FocusedMonitorOrigin returns the (x, y) origin of the focused Hyprland monitor.
func FocusedMonitorOrigin(ctx context.Context, hc *hypr.Client) (int32, int32) {
	if hc == nil {
		return 0, 0
	}
	raw, err := hc.Monitors(ctx)
	if err != nil {
		return 0, 0
	}
	var mons []struct {
		X       int32 `json:"x"`
		Y       int32 `json:"y"`
		Focused bool  `json:"focused"`
	}
	if json.Unmarshal(raw, &mons) != nil {
		return 0, 0
	}
	for _, m := range mons {
		if m.Focused {
			return m.X, m.Y
		}
	}
	return 0, 0
}

// AttachCursorOverlay wires an overlay.Cursor to dev's OnMove/OnClick hooks.
func AttachCursorOverlay(dev *uinput.Device, cur *overlay.Cursor, minX, minY, monX, monY int32) {
	if dev == nil || cur == nil {
		return
	}
	dev.OnMove = func(x, y int32) {
		cur.Move(x+minX-monX, y+minY-monY)
	}
	dev.OnClick = func(x, y int32) {
		cur.PulseClick(x+minX-monX, y+minY-monY)
	}
}

// ExecuteInput runs an InputRequest against an open uinput.Device.
func ExecuteInput(dev *uinput.Device, req InputRequest) error {
	prevSpeed := dev.Speed
	prevFast := dev.Fast
	if req.Speed > 0 {
		dev.Speed = req.Speed
	}
	if req.Fast {
		dev.Fast = true
	}
	defer func() {
		dev.Speed = prevSpeed
		dev.Fast = prevFast
	}()

	switch req.Kind {
	case "type":
		if req.DelayMs != nil && *req.DelayMs >= 0 {
			return dev.TypeTextWithDelay(req.Text, *req.DelayMs)
		}
		return dev.TypeText(req.Text)
	case "key":
		return dev.KeyCombo(req.Combo)
	case "move":
		return dev.MoveRel(req.DX, req.DY)
	case "move-abs":
		return dev.MoveAbs(req.X, req.Y, req.ScreenW, req.ScreenH)
	case "click":
		btn := req.Button
		if btn == "" {
			btn = "left"
		}
		return dev.Click(btn)
	case "double-click":
		btn := req.Button
		if btn == "" {
			btn = "left"
		}
		return dev.DoubleClick(btn)
	case "click-at":
		btn := req.Button
		if btn == "" {
			btn = "left"
		}
		return dev.ClickAt(req.X, req.Y, req.ScreenW, req.ScreenH, btn)
	case "drag":
		btn := req.Button
		if btn == "" {
			btn = "left"
		}
		return dev.Drag(req.X, req.Y, req.X2, req.Y2, req.ScreenW, req.ScreenH, btn)
	case "scroll":
		return dev.Scroll(req.Delta)
	case "sequence":
		if !req.DryRun && req.ExpectWindow != "" {
			hc, err := hypr.NewClient()
			if err != nil {
				return err
			}
			return dev.ExecuteSequenceWithGuard(req.Steps, func(_ int, _ uinput.SequenceStep) error {
				gctx, gcancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer gcancel()
				return hc.CheckActiveWindowMatches(gctx, req.ExpectWindow)
			})
		}
		return dev.ExecuteSequence(req.Steps)
	default:
		return fmt.Errorf("input: unknown action %q", req.Kind)
	}
}

func inputForwardTimeout(req InputRequest) time.Duration {
	est := 30 * time.Second
	chars := len([]rune(req.Text))
	for _, s := range req.Steps {
		chars += len([]rune(s.Text))
		if s.SleepMs > 0 {
			est += time.Duration(s.SleepMs) * time.Millisecond
		}
		act := strings.ToLower(strings.TrimSpace(s.Action))
		if act == "move_abs" || act == "click_at" || act == "move" {
			est += time.Second
		}
	}
	perCharMs := 200
	if req.DelayMs != nil && *req.DelayMs > 0 {
		if budget := *req.DelayMs*3 + 100; budget > perCharMs {
			perCharMs = budget
		}
	}
	if chars > 0 {
		est += time.Duration(chars) * time.Duration(perCharMs) * time.Millisecond
	}
	if est < 60*time.Second {
		est = 60 * time.Second
	}
	return est
}

// ForwardInput sends an InputRequest over the tray control socket.
// If the tray socket is not running (dial error), it returns (false, nil) so callers can fall back.
// If the tray socket is reachable, it returns (true, err) where err reflects the server's response.
func ForwardInput(ctx context.Context, sockPath string, req InputRequest) (bool, error) {
	if sockPath == "" {
		sockPath = DefaultSocketPath()
	}
	// Never hand keystrokes to a socket another user planted at a predictable path.
	if fi, err := os.Stat(sockPath); err != nil {
		return false, nil
	} else if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return false, nil
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return false, nil
	}
	defer conn.Close()
	// Honor cancellation even when ctx carries no deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(inputForwardTimeout(req)))
	}

	payload, err := json.Marshal(ControlRequest{
		Op:    "input",
		Input: &req,
	})
	if err != nil {
		return true, err
	}
	payload = append(payload, '\n')
	if _, err := conn.Write(payload); err != nil {
		return true, ctxErrOr(ctx, err)
	}

	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return true, ctxErrOr(ctx, err)
	}
	var resp ControlResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return true, err
	}
	if !resp.OK {
		return true, errors.New(resp.Error)
	}
	return true, nil
}

func ctxErrOr(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}
