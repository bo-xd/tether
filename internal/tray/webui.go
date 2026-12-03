package tray

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"tether/internal/policy"
)

const (
	webUIMaxBodyBytes = 1 << 20 // 1 MiB
	webUICookieName   = "tether_ui"
)

type sseEvent struct {
	event string
	data  string
}

// WebUI serves a local-only, token-authenticated settings and audit web interface.
type WebUI struct {
	mgr      *policy.Manager
	onChange func()
	token    string

	mu  sync.Mutex
	ln  net.Listener
	srv *http.Server
	url string

	sseMu      sync.Mutex
	sseClients map[chan sseEvent]struct{}
	lastState  string
	closedCh   chan struct{}
	closeOnce  sync.Once
}

// NewWebUI creates a WebUI backed by mgr. onChange is invoked after config mutations.
func NewWebUI(mgr *policy.Manager, onChange func()) (*WebUI, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("webui: generate token: %w", err)
	}
	return &WebUI{
		mgr:        mgr,
		onChange:   onChange,
		token:      hex.EncodeToString(raw[:]),
		sseClients: make(map[chan sseEvent]struct{}),
		closedCh:   make(chan struct{}),
	}, nil
}

// Start binds to 127.0.0.1:0 and starts serving HTTP in the background.
func (w *WebUI) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("webui: listen: %w", err)
	}
	srv := &http.Server{
		Handler:           w.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	w.mu.Lock()
	w.ln = ln
	w.srv = srv
	w.url = fmt.Sprintf("http://%s/?token=%s", ln.Addr().String(), w.token)
	w.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Best-effort local UI; ignore unexpected close errors.
		}
	}()
	return nil
}

// Close shuts down the HTTP server and closes active SSE streams.
func (w *WebUI) Close() error {
	w.closeOnce.Do(func() {
		close(w.closedCh)
	})
	w.mu.Lock()
	srv := w.srv
	w.mu.Unlock()
	if srv != nil {
		return srv.Close()
	}
	return nil
}

// URL returns the authenticated local URL (e.g. http://127.0.0.1:12345/?token=...).
func (w *WebUI) URL() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.url
}

// Token returns the 128-bit hex session token.
func (w *WebUI) Token() string {
	return w.token
}

// Handler returns the HTTP handler for testing without binding a port.
func (w *WebUI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", w.withRequestGuard(true, w.handleIndex))
	mux.HandleFunc("/api/config", w.withRequestGuard(false, w.handleConfig))
	mux.HandleFunc("/api/reload", w.withRequestGuard(false, w.handleReload))
	mux.HandleFunc("/api/audit", w.withRequestGuard(false, w.handleAudit))
	mux.HandleFunc("/api/pause", w.withRequestGuard(false, w.handlePause))
	mux.HandleFunc("/api/events", w.withRequestGuard(false, w.handleEvents))
	return mux
}

func setSecurityHeaders(rw http.ResponseWriter) {
	h := rw.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:")
}

func (w *WebUI) validToken(tok string) bool {
	return len(tok) == len(w.token) && subtle.ConstantTimeCompare([]byte(tok), []byte(w.token)) == 1
}

// withRequestGuard enforces security headers, DNS-rebinding/Origin checks, and session token auth.
// Cookie fallback is allowed only for safe GET/HEAD requests on the static HTML index shell so
// browser refreshes continue to work after stripping ?token= from the address bar, while all
// /api/* endpoints strictly require an explicit token header or query parameter.
func (w *WebUI) withRequestGuard(allowSafeCookie bool, next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(rw)

		w.mu.Lock()
		boundAddr := ""
		if w.ln != nil {
			boundAddr = w.ln.Addr().String()
		}
		w.mu.Unlock()

		// Prevent DNS rebinding when serving on a real loopback listener.
		if boundAddr != "" && r.Host != boundAddr {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusForbidden)
			_, _ = rw.Write([]byte(`{"error":"invalid host"}`))
			return
		}

		// Defense-in-depth against cross-origin state-changing requests.
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusForbidden)
			_, _ = rw.Write([]byte(`{"error":"invalid origin"}`))
			return
		}

		tok := r.Header.Get("X-Session-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok == "" && allowSafeCookie && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if c, err := r.Cookie(webUICookieName); err == nil {
				tok = c.Value
			}
		}
		if !w.validToken(tok) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = rw.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next(rw, r)
	}
}

func (w *WebUI) handleIndex(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(rw, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if qtok := r.URL.Query().Get("token"); w.validToken(qtok) {
		http.SetCookie(rw, &http.Cookie{
			Name:     webUICookieName,
			Value:    w.token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = rw.Write([]byte(webUIHTML))
}

func (w *WebUI) handleConfig(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(rw).Encode(w.mgr.Config())
	case http.MethodPost:
		r.Body = http.MaxBytesReader(rw, r.Body, webUIMaxBodyBytes)
		var incoming policy.Config
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&incoming); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
			return
		}
		err := w.mgr.Update(func(c *policy.Config) {
			c.Paused = incoming.Paused
			c.ReadOnly = incoming.ReadOnly
			c.AllowExec = incoming.AllowExec
			c.AllowHypr = incoming.AllowHypr
			c.AllowUinput = incoming.AllowUinput
			c.AllowCDP = incoming.AllowCDP
			c.AllowScreen = incoming.AllowScreen
			c.AllowConcurrent = incoming.AllowConcurrent
			c.InputSpeed = incoming.InputSpeed
			c.ExecDenyPatterns = cleanPatterns(incoming.ExecDenyPatterns)
			c.PathDenyPatterns = cleanPatterns(incoming.PathDenyPatterns)
			c.WindowDenyPatterns = cleanPatterns(incoming.WindowDenyPatterns)
			c.CDPAllowDomains = cleanPatterns(incoming.CDPAllowDomains)
			c.CDPDenyPatterns = cleanPatterns(incoming.CDPDenyPatterns)
			c.MaxOutputBytes = incoming.MaxOutputBytes
			c.MaxOutputLines = incoming.MaxOutputLines
			if incoming.AuditCapacity > 0 {
				c.AuditCapacity = incoming.AuditCapacity
			}
		})
		if err != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.PublishState()
		if w.onChange != nil {
			w.onChange()
		}
		_ = json.NewEncoder(rw).Encode(w.mgr.Config())
	default:
		rw.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func cleanPatterns(in []string) []string {
	if in == nil {
		return []string{}
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (w *WebUI) handleReload(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	if err := w.mgr.Reload(); err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.PublishState()
	if w.onChange != nil {
		w.onChange()
	}
	_ = json.NewEncoder(rw).Encode(w.mgr.Config())
}

func (w *WebUI) handlePause(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	var body struct {
		Paused *bool `json:"paused"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, webUIMaxBodyBytes))
	if err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
		return
	}
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &body); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
			return
		}
	}
	if err := w.mgr.Update(func(c *policy.Config) {
		if body.Paused != nil {
			c.Paused = *body.Paused
		} else {
			c.Paused = !c.Paused
		}
	}); err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.PublishState()
	if w.onChange != nil {
		w.onChange()
	}
	_ = json.NewEncoder(rw).Encode(w.mgr.Config())
}

// PublishAudit pushes a real-time audit event to all connected SSE clients.
func (w *WebUI) PublishAudit(entry policy.AuditEntry) {
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	w.broadcast(sseEvent{event: "audit", data: string(b)})
}

// PublishState pushes the current policy config to all connected SSE clients
// whenever it has changed since the last broadcast.
func (w *WebUI) PublishState() {
	b, err := json.Marshal(w.mgr.Config())
	if err != nil {
		return
	}
	payload := string(b)

	w.sseMu.Lock()
	if payload == w.lastState {
		w.sseMu.Unlock()
		return
	}
	w.lastState = payload
	clients := make([]chan sseEvent, 0, len(w.sseClients))
	for ch := range w.sseClients {
		clients = append(clients, ch)
	}
	w.sseMu.Unlock()

	ev := sseEvent{event: "state", data: payload}
	for _, ch := range clients {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (w *WebUI) broadcast(ev sseEvent) {
	w.sseMu.Lock()
	clients := make([]chan sseEvent, 0, len(w.sseClients))
	for ch := range w.sseClients {
		clients = append(clients, ch)
	}
	w.sseMu.Unlock()

	for _, ch := range clients {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (w *WebUI) handleEvents(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := rw.(http.Flusher)
	if !ok {
		http.Error(rw, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	_ = http.NewResponseController(rw).SetWriteDeadline(time.Time{})

	rw.Header().Set("Content-Type", "text/event-stream")
	rw.Header().Set("Cache-Control", "no-cache")
	rw.Header().Set("Connection", "keep-alive")
	rw.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan sseEvent, 64)
	w.sseMu.Lock()
	w.sseClients[ch] = struct{}{}
	w.sseMu.Unlock()
	defer func() {
		w.sseMu.Lock()
		delete(w.sseClients, ch)
		w.sseMu.Unlock()
	}()

	rw.WriteHeader(http.StatusOK)
	if initData, err := json.Marshal(w.mgr.Config()); err == nil {
		if _, err := fmt.Fprintf(rw, "event: state\ndata: %s\n\n", initData); err != nil {
			return
		}
	}
	flusher.Flush()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-w.closedCh:
			return
		case ev := <-ch:
			if _, err := fmt.Fprintf(rw, "event: %s\ndata: %s\n\n", ev.event, ev.data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := fmt.Fprint(rw, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (w *WebUI) handleAudit(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	limit := w.mgr.Config().AuditCapacity
	if limit <= 0 {
		limit = 100
	}
	entries := w.mgr.RecentAudit(limit)
	if entries == nil {
		entries = []policy.AuditEntry{}
	}
	_ = json.NewEncoder(rw).Encode(entries)
}

const webUIHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>tether Settings</title>
<style>
  :root {
    --bg: #0f1117; --card: #181b24; --border: #2a2f3d;
    --text: #e6e8ef; --muted: #9ca3af; --accent: #10b981;
    --danger: #ef4444; --warn: #f59e0b;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0; padding: 24px; font-family: system-ui, -apple-system, sans-serif;
    background: var(--bg); color: var(--text); line-height: 1.5;
  }
  .wrap { max-width: 980px; margin: 0 auto; display: grid; gap: 18px; }
  .topbar {
    position: sticky; top: 0; z-index: 10;
    display: flex; justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap;
    padding: 12px 16px; margin: -12px -16px 0;
    background: rgba(15, 17, 23, 0.88); backdrop-filter: blur(8px);
    border-bottom: 1px solid var(--border); border-radius: 10px;
  }
  .title-group { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
  h1 { margin: 0; font-size: 20px; font-weight: 600; }
  h2 { margin: 0 0 12px; font-size: 13px; font-weight: 600; color: var(--muted); text-transform: uppercase; letter-spacing: .05em; }
  .badge {
    font-size: 12px; font-weight: 600; padding: 2px 10px; border-radius: 999px;
    border: 1px solid var(--border); background: #12151d;
  }
  .badge.active { color: var(--accent); border-color: rgba(16,185,129,.4); }
  .badge.ro { color: var(--warn); border-color: rgba(245,158,11,.4); }
  .badge.paused { color: var(--danger); border-color: rgba(239,68,68,.4); }
  .badge.live { color: var(--accent); border-color: rgba(16,185,129,.4); }
  .badge.offline { color: var(--warn); border-color: rgba(245,158,11,.4); }
  .badge.dirty { color: var(--warn); border-color: rgba(245,158,11,.45); display: none; }
  .badge.dirty.show { display: inline-block; }
  .latency { font-size: 12px; font-family: ui-monospace, monospace; color: var(--muted); }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 18px; }
  .toggles { display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr)); gap: 10px; }
  label.toggle {
    display: flex; align-items: flex-start; gap: 10px; padding: 10px 12px;
    background: #12151d; border: 1px solid var(--border); border-radius: 8px; cursor: pointer;
    user-select: none; transition: border-color .15s, background .15s;
  }
  label.toggle:hover { border-color: #3b4254; }
  label.toggle.checked { border-color: rgba(16,185,129,.45); background: rgba(16,185,129,.06); }
  label.toggle.warn.checked { border-color: rgba(245,158,11,.5); background: rgba(245,158,11,.07); }
  label.toggle.danger.checked { border-color: rgba(239,68,68,.5); background: rgba(239,68,68,.07); }
  label.toggle input { margin-top: 3px; accent-color: var(--accent); }
  .toggle-text { display: flex; flex-direction: column; gap: 2px; }
  .toggle-title { font-size: 13px; font-weight: 600; }
  .toggle-desc { font-size: 11px; color: var(--muted); line-height: 1.3; }
  .grid2 { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 14px; }
  textarea, input[type=number], input[type=search], select {
    width: 100%; background: #12151d; color: var(--text); border: 1px solid var(--border);
    border-radius: 8px; padding: 8px 10px; font-family: ui-monospace, monospace; font-size: 12px;
  }
  textarea { min-height: 92px; resize: vertical; }
  :focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
  .field-head { display: flex; justify-content: space-between; align-items: baseline; margin-bottom: 4px; gap: 8px; }
  .field-label { display: block; font-size: 12px; color: var(--muted); margin-bottom: 4px; }
  .field-head .field-label { margin-bottom: 0; }
  .rule-count { font-size: 11px; font-family: ui-monospace, monospace; color: var(--muted); }
  .section-hint { font-size: 12px; color: var(--muted); margin: -6px 0 12px; }
  .actions { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  button {
    background: var(--accent); color: #052e16; border: 0; border-radius: 8px;
    padding: 8px 16px; font-weight: 600; cursor: pointer; font-size: 13px;
  }
  button.secondary { background: #262b38; color: var(--text); }
  button.pause-btn { background: var(--danger); color: #fff; }
  button.pause-btn.is-paused { background: var(--accent); color: #052e16; }
  .status { font-size: 13px; color: var(--muted); min-height: 20px; }
  .status.err { color: var(--danger); }
  .audit-head { display: flex; justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap; margin-bottom: 10px; }
  .audit-controls { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .audit-controls input[type=search] { width: 200px; font-family: system-ui, -apple-system, sans-serif; }
  .audit-controls select { width: auto; font-family: system-ui, -apple-system, sans-serif; }
  .audit-count { font-size: 12px; color: var(--muted); font-family: ui-monospace, monospace; }
  .table-wrap { overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 12px; font-family: ui-monospace, monospace; }
  th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--border); vertical-align: top; }
  td.action-col { word-break: break-word; max-width: 380px; }
  th { color: var(--muted); font-weight: 600; }
  .ok { color: var(--accent); font-weight: 600; } .deny { color: var(--danger); font-weight: 600; }
  .empty { color: var(--muted); text-align: center; padding: 14px; }
</style>
</head>
<body>
<main class="wrap">
  <div class="topbar">
    <div class="title-group">
      <h1>tether Policy &amp; Audit</h1>
      <span id="mode_badge" class="badge active">Active</span>
      <span id="sse_status" class="badge offline">Connecting…</span>
      <span id="latency_badge" class="latency">-- ms</span>
      <span id="dirty_badge" class="badge dirty">Unsaved changes</span>
    </div>
    <div class="actions">
      <button type="button" class="pause-btn" id="btn_pause">Pause</button>
      <button type="button" class="secondary" id="btn_reload">Reload Disk</button>
      <button type="button" id="btn_save" title="Save (Ctrl+S)">Save</button>
    </div>
  </div>
  <div id="msg" class="status" role="status" aria-live="polite"></div>

  <section class="card">
    <h2>Permissions &amp; Mode</h2>
    <div class="toggles">
      <label class="toggle danger"><input type="checkbox" id="paused"><span class="toggle-text"><span class="toggle-title">Paused</span><span class="toggle-desc">Block all tool actions</span></span></label>
      <label class="toggle warn"><input type="checkbox" id="read_only"><span class="toggle-text"><span class="toggle-title">Read-Only Mode</span><span class="toggle-desc">Allow inspection, deny writes</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_exec"><span class="toggle-text"><span class="toggle-title">Allow Exec</span><span class="toggle-desc">Shell commands &amp; scripts</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_hypr"><span class="toggle-text"><span class="toggle-title">Allow Hyprland</span><span class="toggle-desc">Windows &amp; workspaces</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_uinput"><span class="toggle-text"><span class="toggle-title">Allow Input (uinput)</span><span class="toggle-desc">Mouse &amp; keyboard events</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_cdp"><span class="toggle-text"><span class="toggle-title">Allow Browser (CDP)</span><span class="toggle-desc">Chrome DevTools control</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_screen"><span class="toggle-text"><span class="toggle-title">Allow Screen Capture</span><span class="toggle-desc">Screenshots &amp; OCR</span></span></label>
      <label class="toggle"><input type="checkbox" id="allow_concurrent"><span class="toggle-text"><span class="toggle-title">Allow Concurrent Workers</span><span class="toggle-desc">Parallel tool execution</span></span></label>
    </div>
  </section>

  <section class="card">
    <h2>Domain &amp; Pattern Rules</h2>
    <p class="section-hint">One pattern per line. Supports glob wildcards (<code>*</code>).</p>
    <div class="grid2">
      <div><div class="field-head"><label class="field-label" for="exec_deny_patterns">Exec Deny Patterns</label><span class="rule-count" data-count-for="exec_deny_patterns">0 rules</span></div><textarea id="exec_deny_patterns"></textarea></div>
      <div><div class="field-head"><label class="field-label" for="path_deny_patterns">Path Deny Patterns</label><span class="rule-count" data-count-for="path_deny_patterns">0 rules</span></div><textarea id="path_deny_patterns"></textarea></div>
      <div><div class="field-head"><label class="field-label" for="window_deny_patterns">Window Deny Patterns</label><span class="rule-count" data-count-for="window_deny_patterns">0 rules</span></div><textarea id="window_deny_patterns"></textarea></div>
      <div><div class="field-head"><label class="field-label" for="cdp_deny_patterns">CDP Deny Patterns</label><span class="rule-count" data-count-for="cdp_deny_patterns">0 rules</span></div><textarea id="cdp_deny_patterns"></textarea></div>
      <div><div class="field-head"><label class="field-label" for="cdp_allow_domains">CDP Allow Domains (empty = allow all)</label><span class="rule-count" data-count-for="cdp_allow_domains">0 rules</span></div><textarea id="cdp_allow_domains"></textarea></div>
    </div>
  </section>

  <section class="card">
    <h2>Output, Input &amp; Audit Limits</h2>
    <div class="grid2">
      <div><label class="field-label" for="max_output_bytes">Max Output Bytes</label><input type="number" id="max_output_bytes" min="128"></div>
      <div><label class="field-label" for="max_output_lines">Max Output Lines</label><input type="number" id="max_output_lines" min="10"></div>
      <div><label class="field-label" for="input_speed">Input Speed Multiplier (0.25 - 10.0)</label><input type="number" id="input_speed" min="0.25" max="10" step="0.25"></div>
      <div><label class="field-label" for="audit_capacity">Audit Ring Capacity</label><input type="number" id="audit_capacity" min="10"></div>
    </div>
  </section>

  <section class="card">
    <div class="audit-head">
      <div style="display:flex;align-items:center;gap:10px">
        <h2 style="margin:0">Recent Audit Log</h2>
        <span id="audit_count" class="audit-count"></span>
      </div>
      <div class="audit-controls">
        <input type="search" id="audit_search" placeholder="Filter tool, action, reason…" aria-label="Filter audit log">
        <select id="audit_decision" aria-label="Filter by decision">
          <option value="all">All decisions</option>
          <option value="allow">ALLOW only</option>
          <option value="deny">DENY only</option>
        </select>
        <button type="button" class="secondary" id="btn_refresh_audit">Refresh</button>
      </div>
    </div>
    <div class="table-wrap">
      <table>
        <thead><tr><th scope="col">Time</th><th scope="col">Tool</th><th scope="col">Action</th><th scope="col">Decision</th><th scope="col">Reason</th></tr></thead>
        <tbody id="audit_body"></tbody>
      </table>
    </div>
  </section>
</main>

<script>
const urlParams = new URLSearchParams(location.search);
let tok = urlParams.get('token') || '';
if (tok) {
  try {
    sessionStorage.setItem('tether_token', tok);
    history.replaceState(null, '', location.pathname);
  } catch (_) {}
} else {
  try { tok = sessionStorage.getItem('tether_token') || ''; } catch (_) {}
}
const hdrs = {'X-Session-Token': tok, 'Content-Type': 'application/json'};
const toggleIds = ['paused','read_only','allow_exec','allow_hypr','allow_uinput','allow_cdp','allow_screen','allow_concurrent'];
const patternIds = ['exec_deny_patterns','path_deny_patterns','window_deny_patterns','cdp_deny_patterns','cdp_allow_domains'];
const lines = id => document.getElementById(id).value.split('\n').map(s => s.trim()).filter(Boolean);
const setLines = (id, arr) => { document.getElementById(id).value = (arr || []).join('\n'); };
let savedSnapshot = '';
let auditEntries = [];

function currentFormPayload() {
  return {
    paused: document.getElementById('paused').checked,
    read_only: document.getElementById('read_only').checked,
    allow_exec: document.getElementById('allow_exec').checked,
    allow_hypr: document.getElementById('allow_hypr').checked,
    allow_uinput: document.getElementById('allow_uinput').checked,
    allow_cdp: document.getElementById('allow_cdp').checked,
    allow_screen: document.getElementById('allow_screen').checked,
    allow_concurrent: document.getElementById('allow_concurrent').checked,
    exec_deny_patterns: lines('exec_deny_patterns'),
    path_deny_patterns: lines('path_deny_patterns'),
    window_deny_patterns: lines('window_deny_patterns'),
    cdp_deny_patterns: lines('cdp_deny_patterns'),
    cdp_allow_domains: lines('cdp_allow_domains'),
    max_output_bytes: parseInt(document.getElementById('max_output_bytes').value, 10) || 4096,
    max_output_lines: parseInt(document.getElementById('max_output_lines').value, 10) || 100,
    input_speed: parseFloat(document.getElementById('input_speed').value) || 1.0,
    audit_capacity: parseInt(document.getElementById('audit_capacity').value, 10) || 100
  };
}

function updateToggleStyles() {
  toggleIds.forEach(id => {
    const cb = document.getElementById(id);
    if (cb && cb.parentElement) {
      cb.parentElement.classList.toggle('checked', cb.checked);
    }
  });
}

function updateRuleCounts() {
  patternIds.forEach(id => {
    const el = document.querySelector('[data-count-for="' + id + '"]');
    if (!el) return;
    const n = lines(id).length;
    el.textContent = n + (n === 1 ? ' rule' : ' rules');
  });
}

function updateDirtyState() {
  const dirty = savedSnapshot !== '' && JSON.stringify(currentFormPayload()) !== savedSnapshot;
  const badge = document.getElementById('dirty_badge');
  if (badge) badge.classList.toggle('show', dirty);
}

function setStatus(text, isErr) {
  const el = document.getElementById('msg');
  el.textContent = text;
  el.className = isErr ? 'status err' : 'status';
}

function updateBadge(paused, ro) {
  const b = document.getElementById('mode_badge');
  if (paused) { b.textContent = 'Paused'; b.className = 'badge paused'; }
  else if (ro) { b.textContent = 'Read-Only'; b.className = 'badge ro'; }
  else { b.textContent = 'Full Control'; b.className = 'badge active'; }

  const pb = document.getElementById('btn_pause');
  if (pb) {
    pb.textContent = paused ? 'Resume' : 'Pause';
    pb.className = paused ? 'pause-btn is-paused' : 'pause-btn';
    pb.setAttribute('aria-pressed', paused ? 'true' : 'false');
  }
}

function setLatency(ms) {
  const el = document.getElementById('latency_badge');
  if (el) el.textContent = Math.max(0, Math.round(ms)) + ' ms';
}

function setSSEStatus(text, live) {
  const el = document.getElementById('sse_status');
  if (!el) return;
  el.textContent = text;
  el.className = live ? 'badge live' : 'badge offline';
}

function applyCfg(c) {
  toggleIds.forEach(k => {
    document.getElementById(k).checked = !!c[k];
  });
  updateBadge(!!c.paused, !!c.read_only);
  patternIds.forEach(k => setLines(k, c[k]));
  document.getElementById('max_output_bytes').value = c.max_output_bytes || 4096;
  document.getElementById('max_output_lines').value = c.max_output_lines || 100;
  document.getElementById('input_speed').value = c.input_speed || 1.0;
  document.getElementById('audit_capacity').value = c.audit_capacity || 100;
  updateToggleStyles();
  updateRuleCounts();
  savedSnapshot = JSON.stringify(currentFormPayload());
  updateDirtyState();
}

async function readErr(r, fallback) {
  try {
    const j = await r.json();
    if (j && j.error) return fallback + ': ' + j.error;
  } catch (_) {}
  return fallback;
}

async function loadCfg() {
  const t0 = performance.now();
  const r = await fetch('/api/config', {headers: hdrs});
  setLatency(performance.now() - t0);
  if (r.ok) applyCfg(await r.json());
  else setStatus(await readErr(r, 'Failed to load config'), true);
}

async function togglePause() {
  const t0 = performance.now();
  const wantPaused = !document.getElementById('paused').checked;
  const r = await fetch('/api/pause', {method: 'POST', headers: hdrs, body: JSON.stringify({paused: wantPaused})});
  setLatency(performance.now() - t0);
  if (r.ok) {
    const cfg = await r.json();
    applyCfg(cfg);
    setStatus(cfg.paused ? 'Paused.' : 'Resumed.', false);
  } else {
    setStatus(await readErr(r, 'Pause toggle failed'), true);
  }
}

async function saveCfg() {
  const t0 = performance.now();
  const body = currentFormPayload();
  const r = await fetch('/api/config', {method: 'POST', headers: hdrs, body: JSON.stringify(body)});
  setLatency(performance.now() - t0);
  if (r.ok) { applyCfg(await r.json()); setStatus('Saved.', false); }
  else setStatus(await readErr(r, 'Save failed'), true);
}

async function reloadCfg() {
  const dirty = savedSnapshot !== '' && JSON.stringify(currentFormPayload()) !== savedSnapshot;
  if (dirty && !confirm('Discard unsaved changes and reload from disk?')) return;
  const t0 = performance.now();
  const r = await fetch('/api/reload', {method: 'POST', headers: hdrs});
  setLatency(performance.now() - t0);
  if (r.ok) { applyCfg(await r.json()); setStatus('Reloaded from disk.', false); }
  else setStatus(await readErr(r, 'Reload failed'), true);
}

function buildAuditRow(e) {
  const tr = document.createElement('tr');
  const addCell = (text, cls) => {
    const td = document.createElement('td');
    if (cls) td.className = cls;
    td.textContent = text;
    tr.appendChild(td);
  };
  addCell(e.timestamp ? new Date(e.timestamp).toLocaleTimeString() : '');
  addCell(e.tool || '');
  addCell(e.action || '', 'action-col');
  addCell(e.allowed ? 'ALLOW' : 'DENY', e.allowed ? 'ok' : 'deny');
  addCell(e.reason || '');
  return tr;
}

function renderAudit() {
  const q = (document.getElementById('audit_search').value || '').trim().toLowerCase();
  const dec = document.getElementById('audit_decision').value;
  const filtered = auditEntries.filter(e => {
    if (dec === 'allow' && !e.allowed) return false;
    if (dec === 'deny' && e.allowed) return false;
    if (!q) return true;
    return [e.tool, e.action, e.reason].some(v => (v || '').toLowerCase().includes(q));
  });

  const countEl = document.getElementById('audit_count');
  if (countEl) {
    countEl.textContent = auditEntries.length === 0 ? '' :
      (filtered.length === auditEntries.length ? auditEntries.length + ' events' : filtered.length + ' / ' + auditEntries.length);
  }

  const tb = document.getElementById('audit_body');
  tb.replaceChildren();
  if (filtered.length === 0) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 5;
    td.className = 'empty';
    td.textContent = auditEntries.length === 0 ? 'No audit events recorded yet.' : 'No audit events match the current filter.';
    tr.appendChild(td);
    tb.appendChild(tr);
    return;
  }
  for (const e of filtered) {
    tb.appendChild(buildAuditRow(e));
  }
}

function prependAuditRow(e) {
  auditEntries.unshift(e);
  const cap = parseInt(document.getElementById('audit_capacity').value, 10) || 100;
  if (auditEntries.length > cap) {
    auditEntries.length = cap;
  }
  renderAudit();
}

async function loadAudit() {
  const t0 = performance.now();
  const r = await fetch('/api/audit', {headers: hdrs});
  setLatency(performance.now() - t0);
  if (!r.ok) return;
  auditEntries = (await r.json()).slice().reverse();
  renderAudit();
}

function connectEvents() {
  if (!tok || typeof EventSource === 'undefined') {
    setSSEStatus('Offline', false);
    return;
  }
  const es = new EventSource('/api/events?token=' + encodeURIComponent(tok));
  es.onopen = () => setSSEStatus('Live', true);
  es.onerror = () => setSSEStatus('Reconnecting…', false);
  es.addEventListener('state', ev => {
    try { applyCfg(JSON.parse(ev.data)); } catch (_) {}
  });
  es.addEventListener('audit', ev => {
    try { prependAuditRow(JSON.parse(ev.data)); } catch (_) {}
  });
}

document.getElementById('btn_pause').addEventListener('click', togglePause);
document.getElementById('btn_save').addEventListener('click', saveCfg);
document.getElementById('btn_reload').addEventListener('click', reloadCfg);
document.getElementById('btn_refresh_audit').addEventListener('click', loadAudit);
document.getElementById('audit_search').addEventListener('input', renderAudit);
document.getElementById('audit_decision').addEventListener('change', renderAudit);
document.getElementById('paused').addEventListener('change', () => updateBadge(document.getElementById('paused').checked, document.getElementById('read_only').checked));
document.getElementById('read_only').addEventListener('change', () => updateBadge(document.getElementById('paused').checked, document.getElementById('read_only').checked));
toggleIds.forEach(id => document.getElementById(id).addEventListener('change', () => { updateToggleStyles(); updateDirtyState(); }));
patternIds.forEach(id => document.getElementById(id).addEventListener('input', () => { updateRuleCounts(); updateDirtyState(); }));
['max_output_bytes','max_output_lines','input_speed','audit_capacity'].forEach(id => {
  document.getElementById(id).addEventListener('input', updateDirtyState);
});
document.addEventListener('keydown', ev => {
  if ((ev.ctrlKey || ev.metaKey) && ev.key.toLowerCase() === 's') {
    ev.preventDefault();
    saveCfg();
  }
});
window.addEventListener('beforeunload', ev => {
  if (savedSnapshot !== '' && JSON.stringify(currentFormPayload()) !== savedSnapshot) {
    ev.preventDefault();
    ev.returnValue = '';
  }
});

loadCfg();
loadAudit();
connectEvents();
</script>
</body>
</html>
`
