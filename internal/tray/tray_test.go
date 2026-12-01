package tray

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"tether/internal/policy"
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
	sockPath := filepath.Join(dir, "tether.sock")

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

func TestControlSocketInputForwarding(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sockPath := filepath.Join(dir, "tether.sock")

	// 1. When tray socket is not running, ForwardInput returns (false, nil) for clean fallback.
	handled, err := ForwardInput(context.Background(), sockPath, InputRequest{
		Kind:   "type",
		Text:   "hi",
		DryRun: true,
	})
	if handled || err != nil {
		t.Fatalf("expected (false, nil) when socket absent, got (%v, %v)", handled, err)
	}

	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var audited atomic.Int32
	srv, err := StartControlServer(sockPath, mgr, func(tool string, ts time.Time) {
		if tool == "uinput" {
			audited.Add(1)
		}
	}, nil)
	if err != nil {
		t.Fatalf("StartControlServer: %v", err)
	}
	defer srv.Close()

	// 2. First input lazily opens a persistent uinput device.
	zeroDelay := 0
	handled, err = ForwardInput(context.Background(), sockPath, InputRequest{
		Kind:    "type",
		Text:    "ab",
		DelayMs: &zeroDelay,
		DryRun:  true,
	})
	if !handled || err != nil {
		t.Fatalf("first ForwardInput failed: handled=%v err=%v", handled, err)
	}

	srv.kbdMu.Lock()
	firstDev := srv.kbdDev
	firstEvents := 0
	if firstDev != nil {
		firstEvents = len(firstDev.Events)
	}
	srv.kbdMu.Unlock()
	if firstDev == nil || firstEvents == 0 {
		t.Fatalf("expected persistent kbdDev with events after first call, got dev=%v events=%d", firstDev, firstEvents)
	}

	// 3. Subsequent keyboard input reuses kbdDev; pointer input opens ptrDev.
	handled, err = ForwardInput(context.Background(), sockPath, InputRequest{
		Kind:   "key",
		Combo:  "enter",
		DryRun: true,
	})
	if !handled || err != nil {
		t.Fatalf("second keyboard ForwardInput failed: handled=%v err=%v", handled, err)
	}

	srv.kbdMu.Lock()
	secondDev := srv.kbdDev
	secondEvents := len(secondDev.Events)
	srv.kbdMu.Unlock()
	if secondDev != firstDev {
		t.Fatalf("expected persistent kbdDev to be reused across keyboard calls")
	}
	if secondEvents <= firstEvents {
		t.Fatalf("expected events to accumulate on persistent kbdDev (%d <= %d)", secondEvents, firstEvents)
	}

	handled, err = ForwardInput(context.Background(), sockPath, InputRequest{
		Kind:   "click",
		Button: "left",
		DryRun: true,
	})
	if !handled || err != nil {
		t.Fatalf("pointer ForwardInput failed: handled=%v err=%v", handled, err)
	}
	srv.ptrMu.Lock()
	ptrDev := srv.ptrDev
	ptrEvents := 0
	if ptrDev != nil {
		ptrEvents = len(ptrDev.Events)
	}
	srv.ptrMu.Unlock()
	if ptrDev == nil || ptrEvents == 0 {
		t.Fatalf("expected persistent ptrDev with events after pointer call, got dev=%v events=%d", ptrDev, ptrEvents)
	}
	if audited.Load() != 3 {
		t.Fatalf("expected 3 uinput audit callbacks, got %d", audited.Load())
	}

	// 4. Policy denial on the tray server returns (true, err) and does not fall back.
	if err := mgr.Update(func(c *policy.Config) { c.AllowUinput = false }); err != nil {
		t.Fatalf("Update policy: %v", err)
	}
	handled, err = ForwardInput(context.Background(), sockPath, InputRequest{
		Kind:   "scroll",
		Delta:  1,
		DryRun: true,
	})
	if !handled || err == nil {
		t.Fatalf("expected (true, error) on policy denial, got (%v, %v)", handled, err)
	}

	recent := mgr.RecentAudit(1)
	if len(recent) != 1 || recent[0].Tool != "uinput" || recent[0].Allowed {
		t.Fatalf("expected denied uinput audit entry, got %+v", recent)
	}

	// 5. Closing the server closes and clears the persistent uinput devices.
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	srv.kbdMu.Lock()
	closedKbd := srv.kbdDev
	srv.kbdMu.Unlock()
	srv.ptrMu.Lock()
	closedPtr := srv.ptrDev
	srv.ptrMu.Unlock()
	if closedKbd != nil || closedPtr != nil {
		t.Fatalf("expected kbdDev and ptrDev to be nil after Close, got kbd=%v ptr=%v", closedKbd, closedPtr)
	}

	// 6. Calling handleInput after Close() must not reopen a uinput device.
	resp := srv.handleInput(&InputRequest{Kind: "click", Button: "left", DryRun: true})
	if resp.OK || resp.Error == "" {
		t.Fatalf("expected handleInput after Close to fail, got %+v", resp)
	}
	srv.ptrMu.Lock()
	afterCloseDev := srv.ptrDev
	srv.ptrMu.Unlock()
	if afterCloseDev != nil {
		t.Fatalf("expected uinputDev to remain nil after Close, got %v", afterCloseDev)
	}
}
