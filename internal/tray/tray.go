package tray

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ai-control/internal/policy"
)

// DefaultSocketPath returns $XDG_RUNTIME_DIR/ai-control.sock (or /tmp/ai-control-<uid>.sock).
func DefaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "ai-control.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("ai-control-%d.sock", os.Getuid()))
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

	syncTray := func() {
		cfg := mgr.Config()
		mu.RLock()
		lt := lastTool
		lat := lastActionTime
		t := sni
		w := webUI
		mu.RUnlock()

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
	sni = NewTray(State{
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
	defer ctrl.Close()

	// Periodically refresh config mtime and "Last: <tool> (<age> ago)" readout.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			changed, _ := mgr.ReloadIfChanged()
			mu.RLock()
			hasAction := !lastActionTime.IsZero()
			mu.RUnlock()
			if changed || hasAction {
				syncTray()
			}
		}
	}
}

// --- Unix Control Socket Server (newline-delimited JSON RPC) ---

// ControlRequest is a single newline-delimited JSON RPC request on ai-control.sock.
type ControlRequest struct {
	Op      string `json:"op"` // "get_state", "record_audit", "reload"
	Tool    string `json:"tool,omitempty"`
	Action  string `json:"action,omitempty"`
	Allowed bool   `json:"allowed,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ControlResponse is the JSON RPC reply on ai-control.sock.
type ControlResponse struct {
	OK     bool           `json:"ok"`
	Error  string         `json:"error,omitempty"`
	Config *policy.Config `json:"config,omitempty"`
}

// ControlServer serves newline-delimited JSON RPC over a Unix domain socket.
type ControlServer struct {
	path     string
	ln       net.Listener
	mgr      *policy.Manager
	onAudit  func(tool string, ts time.Time)
	onReload func()
}

// StartControlServer binds a Unix socket at path (removing any stale socket file).
func StartControlServer(path string, mgr *policy.Manager, onAudit func(tool string, ts time.Time), onReload func()) (*ControlServer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("control socket mkdir: %w", err)
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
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
	}
	go cs.serve()
	return cs, nil
}

// Close closes the socket listener and removes the socket file.
func (cs *ControlServer) Close() error {
	err := cs.ln.Close()
	_ = os.Remove(cs.path)
	return err
}

func (cs *ControlServer) serve() {
	for {
		conn, err := cs.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go cs.handleConn(conn)
	}
}

func (cs *ControlServer) handleConn(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req ControlRequest
		var resp ControlResponse
		if err := json.Unmarshal(line, &req); err != nil {
			resp = ControlResponse{OK: false, Error: err.Error()}
		} else {
			resp = cs.dispatch(req)
		}
		out, _ := json.Marshal(resp)
		out = append(out, '\n')
		_, _ = conn.Write(out)
	}
}

func (cs *ControlServer) dispatch(req ControlRequest) ControlResponse {
	switch req.Op {
	case "get_state":
		cfg := cs.mgr.Config()
		return ControlResponse{OK: true, Config: &cfg}

	case "record_audit":
		cs.mgr.RecordAudit(req.Tool, req.Action, req.Allowed, req.Reason)
		if cs.onAudit != nil {
			cs.onAudit(req.Tool, time.Now())
		}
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

	default:
		return ControlResponse{OK: false, Error: fmt.Sprintf("unknown op %q", req.Op)}
	}
}
