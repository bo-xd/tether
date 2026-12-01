package tray

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"

	"tether/internal/policy"
)

// WebUI serves a local-only, token-authenticated settings and audit web interface.
type WebUI struct {
	mgr      *policy.Manager
	onChange func()
	token    string

	mu  sync.Mutex
	ln  net.Listener
	srv *http.Server
	url string
}

// NewWebUI creates a WebUI backed by mgr. onChange is invoked after config mutations.
func NewWebUI(mgr *policy.Manager, onChange func()) (*WebUI, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("webui: generate token: %w", err)
	}
	return &WebUI{
		mgr:      mgr,
		onChange: onChange,
		token:    hex.EncodeToString(raw[:]),
	}, nil
}

// Start binds to 127.0.0.1:0 and starts serving HTTP in the background.
func (w *WebUI) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("webui: listen: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", w.withAuth(w.handleIndex))
	mux.HandleFunc("/api/config", w.withAuth(w.handleConfig))
	mux.HandleFunc("/api/reload", w.withAuth(w.handleReload))
	mux.HandleFunc("/api/audit", w.withAuth(w.handleAudit))

	srv := &http.Server{Handler: mux}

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

// Close shuts down the HTTP server.
func (w *WebUI) Close() error {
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
	mux.HandleFunc("/", w.withAuth(w.handleIndex))
	mux.HandleFunc("/api/config", w.withAuth(w.handleConfig))
	mux.HandleFunc("/api/reload", w.withAuth(w.handleReload))
	mux.HandleFunc("/api/audit", w.withAuth(w.handleAudit))
	return mux
}

func (w *WebUI) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Session-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(w.token)) != 1 {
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
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = rw.Write([]byte(webUIHTML))
}

func (w *WebUI) handleConfig(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(rw).Encode(w.mgr.Config())
	case http.MethodPost:
		var incoming policy.Config
		if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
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
			c.ExecDenyPatterns = incoming.ExecDenyPatterns
			c.PathDenyPatterns = incoming.PathDenyPatterns
			c.WindowDenyPatterns = incoming.WindowDenyPatterns
			c.CDPDenyPatterns = incoming.CDPDenyPatterns
			c.MaxOutputBytes = incoming.MaxOutputBytes
			c.MaxOutputLines = incoming.MaxOutputLines
		})
		if err != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
			return
		}
		if w.onChange != nil {
			w.onChange()
		}
		_ = json.NewEncoder(rw).Encode(w.mgr.Config())
	default:
		rw.WriteHeader(http.StatusMethodNotAllowed)
	}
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
	if w.onChange != nil {
		w.onChange()
	}
	_ = json.NewEncoder(rw).Encode(w.mgr.Config())
}

func (w *WebUI) handleAudit(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	entries := w.mgr.RecentAudit(100)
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
  .wrap { max-width: 920px; margin: 0 auto; display: grid; gap: 18px; }
  h1 { margin: 0; font-size: 20px; font-weight: 600; }
  h2 { margin: 0 0 12px; font-size: 15px; font-weight: 600; color: var(--muted); text-transform: uppercase; letter-spacing: .04em; }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 18px; }
  .toggles { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 10px; }
  label.toggle {
    display: flex; align-items: center; gap: 8px; padding: 8px 10px;
    background: #12151d; border: 1px solid var(--border); border-radius: 8px; cursor: pointer;
  }
  .grid2 { display: grid; grid-template-columns: repeat(auto-fit, minmax(300px, 1fr)); gap: 14px; }
  textarea, input[type=number] {
    width: 100%; background: #12151d; color: var(--text); border: 1px solid var(--border);
    border-radius: 8px; padding: 8px 10px; font-family: ui-monospace, monospace; font-size: 12px;
  }
  textarea { min-height: 96px; resize: vertical; }
  .field-label { display: block; font-size: 12px; color: var(--muted); margin-bottom: 4px; }
  .actions { display: flex; gap: 10px; align-items: center; }
  button {
    background: var(--accent); color: #052e16; border: 0; border-radius: 8px;
    padding: 8px 16px; font-weight: 600; cursor: pointer;
  }
  button.secondary { background: #262b38; color: var(--text); }
  .status { font-size: 13px; color: var(--muted); }
  table { width: 100%; border-collapse: collapse; font-size: 12px; font-family: ui-monospace, monospace; }
  th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--border); }
  th { color: var(--muted); font-weight: 600; }
  .ok { color: var(--accent); } .deny { color: var(--danger); }
</style>
</head>
<body>
<div class="wrap">
  <div style="display:flex;justify-content:space-between;align-items:center">
    <h1>tether Policy &amp; Audit</h1>
    <div class="actions">
      <button class="secondary" onclick="reloadCfg()">Reload Disk</button>
      <button onclick="saveCfg()">Save</button>
    </div>
  </div>
  <div id="msg" class="status"></div>

  <div class="card">
    <h2>Permissions &amp; Mode</h2>
    <div class="toggles">
      <label class="toggle"><input type="checkbox" id="paused"> Paused</label>
      <label class="toggle"><input type="checkbox" id="read_only"> Read-Only Mode</label>
      <label class="toggle"><input type="checkbox" id="allow_exec"> Allow Exec</label>
      <label class="toggle"><input type="checkbox" id="allow_hypr"> Allow Hyprland</label>
      <label class="toggle"><input type="checkbox" id="allow_uinput"> Allow Input (uinput)</label>
      <label class="toggle"><input type="checkbox" id="allow_cdp"> Allow Browser (CDP)</label>
      <label class="toggle"><input type="checkbox" id="allow_screen"> Allow Screen Capture</label>
      <label class="toggle"><input type="checkbox" id="allow_concurrent"> Allow Concurrent Workers</label>
    </div>
  </div>

  <div class="card">
    <h2>Exclusion Patterns (one per line)</h2>
    <div class="grid2">
      <div><span class="field-label">Exec Deny Patterns</span><textarea id="exec_deny_patterns"></textarea></div>
      <div><span class="field-label">Path Deny Patterns</span><textarea id="path_deny_patterns"></textarea></div>
      <div><span class="field-label">Window Deny Patterns</span><textarea id="window_deny_patterns"></textarea></div>
      <div><span class="field-label">CDP Deny Patterns</span><textarea id="cdp_deny_patterns"></textarea></div>
    </div>
  </div>

  <div class="card">
    <h2>Output &amp; Input Limits</h2>
    <div class="grid2">
      <div><span class="field-label">Max Output Bytes</span><input type="number" id="max_output_bytes" min="128"></div>
      <div><span class="field-label">Max Output Lines</span><input type="number" id="max_output_lines" min="10"></div>
      <div><span class="field-label">Input Speed Multiplier (0.25 - 10.0)</span><input type="number" id="input_speed" min="0.25" max="10" step="0.25"></div>
    </div>
  </div>

  <div class="card">
    <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:8px">
      <h2 style="margin:0">Recent Audit Log</h2>
      <button class="secondary" onclick="loadAudit()">Refresh</button>
    </div>
    <table>
      <thead><tr><th>Time</th><th>Tool</th><th>Action</th><th>Decision</th><th>Reason</th></tr></thead>
      <tbody id="audit_body"></tbody>
    </table>
  </div>
</div>

<script>
const tok = new URLSearchParams(location.search).get('token') || '';
const hdrs = {'X-Session-Token': tok, 'Content-Type': 'application/json'};
const lines = id => document.getElementById(id).value.split('\n').map(s => s.trim()).filter(Boolean);
const setLines = (id, arr) => document.getElementById(id).value = (arr || []).join('\n');

function applyCfg(c) {
  ['paused','read_only','allow_exec','allow_hypr','allow_uinput','allow_cdp','allow_screen','allow_concurrent'].forEach(k => {
    document.getElementById(k).checked = !!c[k];
  });
  setLines('exec_deny_patterns', c.exec_deny_patterns);
  setLines('path_deny_patterns', c.path_deny_patterns);
  setLines('window_deny_patterns', c.window_deny_patterns);
  setLines('cdp_deny_patterns', c.cdp_deny_patterns);
  document.getElementById('max_output_bytes').value = c.max_output_bytes || 4096;
  document.getElementById('max_output_lines').value = c.max_output_lines || 100;
  document.getElementById('input_speed').value = c.input_speed || 1.0;
}

async function loadCfg() {
  const r = await fetch('/api/config', {headers: hdrs});
  if (r.ok) applyCfg(await r.json());
}

async function saveCfg() {
  const body = {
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
    max_output_bytes: parseInt(document.getElementById('max_output_bytes').value, 10) || 4096,
    max_output_lines: parseInt(document.getElementById('max_output_lines').value, 10) || 100,
    input_speed: parseFloat(document.getElementById('input_speed').value) || 1.0
  };
  const r = await fetch('/api/config', {method: 'POST', headers: hdrs, body: JSON.stringify(body)});
  const msg = document.getElementById('msg');
  if (r.ok) { applyCfg(await r.json()); msg.textContent = 'Saved.'; }
  else { msg.textContent = 'Save failed.'; }
}

async function reloadCfg() {
  const r = await fetch('/api/reload', {method: 'POST', headers: hdrs});
  const msg = document.getElementById('msg');
  if (r.ok) { applyCfg(await r.json()); msg.textContent = 'Reloaded from disk.'; }
  else { msg.textContent = 'Reload failed.'; }
}

async function loadAudit() {
  const r = await fetch('/api/audit', {headers: hdrs});
  if (!r.ok) return;
  const rows = (await r.json()).slice().reverse();
  const tb = document.getElementById('audit_body');
  tb.innerHTML = '';
  for (const e of rows) {
    const tr = document.createElement('tr');
    const t = e.timestamp ? new Date(e.timestamp).toLocaleTimeString() : '';
    tr.innerHTML = '<td>' + t + '</td><td>' + esc(e.tool) + '</td><td>' + esc(e.action) +
      '</td><td class="' + (e.allowed ? 'ok' : 'deny') + '">' + (e.allowed ? 'ALLOW' : 'DENY') +
      '</td><td>' + esc(e.reason || '') + '</td>';
    tb.appendChild(tr);
  }
}

function esc(s) {
  return String(s).replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
}

loadCfg();
loadAudit();
</script>
</body>
</html>
`
