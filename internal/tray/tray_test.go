package tray

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ai-control/internal/policy"
)

func TestWebUITokenAuthAndConfigSave(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var changed atomic.Int32
	ui, err := NewWebUI(mgr, func() {
		changed.Add(1)
	})
	if err != nil {
		t.Fatalf("NewWebUI: %v", err)
	}
	if len(ui.Token()) != 32 {
		t.Fatalf("expected 32-char hex token, got %d", len(ui.Token()))
	}
	h := ui.Handler()

	// Unauthenticated request must fail with 401.
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Wrong token must fail with 401.
	req = httptest.NewRequest(http.MethodGet, "/api/config?token=wrong", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", rec.Code)
	}

	// Valid query token on "/" serves HTML.
	req = httptest.NewRequest(http.MethodGet, "/?token="+ui.Token(), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on / with valid token, got %d", rec.Code)
	}

	// Valid X-Session-Token header on POST /api/config updates policy and persists.
	updated := policy.DefaultConfig()
	updated.Paused = true
	updated.ReadOnly = true
	updated.AllowExec = false
	updated.AllowScreen = false
	updated.MaxOutputBytes = 2048
	updated.MaxOutputLines = 50
	payload, _ := json.Marshal(updated)

	req = httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(payload))
	req.Header.Set("X-Session-Token", ui.Token())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config failed: %d %s", rec.Code, rec.Body.String())
	}
	if changed.Load() != 1 {
		t.Fatalf("expected onChange called once, got %d", changed.Load())
	}

	gotCfg := mgr.Config()
	if !gotCfg.Paused || !gotCfg.ReadOnly || gotCfg.AllowExec || gotCfg.AllowScreen || gotCfg.MaxOutputBytes != 2048 {
		t.Fatalf("unexpected persisted config: %+v", gotCfg)
	}

	// Audit endpoint returns recorded entries.
	mgr.RecordAudit("exec", "ls -la", true, "")
	req = httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	req.Header.Set("X-Session-Token", ui.Token())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/audit failed: %d", rec.Code)
	}
	var entries []policy.AuditEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("decode audit response: %v", err)
	}
	if len(entries) != 1 || entries[0].Tool != "exec" || !entries[0].Allowed {
		t.Fatalf("unexpected audit entries: %+v", entries)
	}
}

func TestControlSocketRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sockPath := filepath.Join(dir, "ai-control.sock")

	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var auditedTool atomic.Value
	var reloaded atomic.Int32
	srv, err := StartControlServer(sockPath, mgr, func(tool string, ts time.Time) {
		auditedTool.Store(tool)
	}, func() {
		reloaded.Add(1)
	})
	if err != nil {
		t.Fatalf("StartControlServer: %v", err)
	}
	defer srv.Close()

	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial unix socket: %v", err)
	}
	defer conn.Close()

	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	call := func(req ControlRequest) ControlResponse {
		b, _ := json.Marshal(req)
		_, _ = rw.Write(append(b, '\n'))
		_ = rw.Flush()
		line, err := rw.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		var resp ControlResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		return resp
	}

	// 1. get_state
	r1 := call(ControlRequest{Op: "get_state"})
	if !r1.OK || r1.Config == nil || !r1.Config.AllowExec {
		t.Fatalf("unexpected get_state response: %+v", r1)
	}

	// 2. record_audit
	r2 := call(ControlRequest{
		Op:      "record_audit",
		Tool:    "hypr_dispatch",
		Action:  "hl.dsp.focus({workspace=2})",
		Allowed: true,
	})
	if !r2.OK {
		t.Fatalf("record_audit failed: %+v", r2)
	}
	if auditedTool.Load() != "hypr_dispatch" {
		t.Fatalf("expected onAudit with hypr_dispatch, got %v", auditedTool.Load())
	}
	recent := mgr.RecentAudit(5)
	if len(recent) != 1 || recent[0].Tool != "hypr_dispatch" {
		t.Fatalf("expected audit entry in manager, got %+v", recent)
	}

	// 3. reload
	r3 := call(ControlRequest{Op: "reload"})
	if !r3.OK || r3.Config == nil || reloaded.Load() != 1 {
		t.Fatalf("reload failed: %+v (reloaded=%d)", r3, reloaded.Load())
	}

	// 4. unknown op
	r4 := call(ControlRequest{Op: "bogus"})
	if r4.OK || r4.Error == "" {
		t.Fatalf("expected error for unknown op, got %+v", r4)
	}
}
