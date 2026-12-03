package tray

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tether/internal/policy"
	"tether/internal/uinput"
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

func startMockHyprForTray(t *testing.T, monitorsJSON, activeWinJSON string) {
	t.Helper()
	runtimeDir := t.TempDir()
	sig := "test-sig"
	hyprDir := filepath.Join(runtimeDir, "hypr", sig)
	if err := os.MkdirAll(hyprDir, 0o700); err != nil {
		t.Fatalf("mkdir hypr dir: %v", err)
	}
	sockPath := filepath.Join(hyprDir, ".socket.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", sig)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				n, _ := c.Read(buf)
				cmd := strings.TrimSpace(string(buf[:n]))
				switch cmd {
				case "j/monitors":
					_, _ = c.Write([]byte(monitorsJSON))
				case "j/activewindow":
					_, _ = c.Write([]byte(activeWinJSON))
				default:
					_, _ = c.Write([]byte("unknown"))
				}
			}(conn)
		}
	}()
}

func TestResolveInputOffsetsActiveWindowOverridesScreenSize(t *testing.T) {
	startMockHyprForTray(t,
		`[{"id":0,"x":0,"y":0,"width":2880,"height":1800,"scale":2,"transform":0}]`,
		`{"at":[5,39],"size":[1430,856]}`,
	)

	req := InputRequest{
		Kind:         "click-at",
		X:            100,
		Y:            50,
		ScreenW:      1430,
		ScreenH:      856,
		ActiveWindow: true,
	}
	if err := ResolveInputOffsets(context.Background(), &req); err != nil {
		t.Fatalf("ResolveInputOffsets: %v", err)
	}
	if req.X != 105 || req.Y != 89 || req.ScreenW != 1440 || req.ScreenH != 900 {
		t.Fatalf("got (%d,%d) on %dx%d, want (105,89) on 1440x900", req.X, req.Y, req.ScreenW, req.ScreenH)
	}

	seqReq := InputRequest{
		Kind: "sequence",
		Steps: []uinput.SequenceStep{
			{Action: "click_at", X: 200, Y: 100, ScreenW: 1430, ScreenH: 856, ActiveWindow: true},
		},
	}
	if err := ResolveInputOffsets(context.Background(), &seqReq); err != nil {
		t.Fatalf("ResolveInputOffsets sequence: %v", err)
	}
	s := seqReq.Steps[0]
	if s.X != 205 || s.Y != 139 || s.ScreenW != 1440 || s.ScreenH != 900 {
		t.Fatalf("sequence step got (%d,%d) on %dx%d, want (205,139) on 1440x900", s.X, s.Y, s.ScreenW, s.ScreenH)
	}
}

func TestResolveInputOffsetsNegativeMonitorOrigin(t *testing.T) {
	startMockHyprForTray(t,
		`[{"id":0,"x":-1920,"y":0,"width":1920,"height":1080,"scale":1},{"id":1,"x":0,"y":0,"width":2880,"height":1800,"scale":2}]`,
		`{"at":[-1915,39],"size":[1910,1000]}`,
	)

	req := InputRequest{
		Kind:         "move-abs",
		X:            100,
		Y:            50,
		ScreenW:      1910,
		ScreenH:      1000,
		ActiveWindow: true,
	}
	if err := ResolveInputOffsets(context.Background(), &req); err != nil {
		t.Fatalf("ResolveInputOffsets: %v", err)
	}
	if req.X != 105 || req.Y != 89 || req.ScreenW != 3360 || req.ScreenH != 1080 {
		t.Fatalf("got (%d,%d) on %dx%d, want (105,89) on 3360x1080", req.X, req.Y, req.ScreenW, req.ScreenH)
	}

	// Mixed sequence: step 0 uses desktop geometry (ScreenW=0), step 1 is already
	// normalized to an explicit ScreenW/ScreenH with ActiveWindow=false and must NOT
	// have minX subtracted.
	mixed := InputRequest{
		Kind: "sequence",
		Steps: []uinput.SequenceStep{
			{Action: "click_at", X: -1800, Y: 100},
			{Action: "click_at", X: 500, Y: 400, ScreenW: 1920, ScreenH: 1080, ActiveWindow: false},
		},
	}
	if err := ResolveInputOffsets(context.Background(), &mixed); err != nil {
		t.Fatalf("ResolveInputOffsets mixed sequence: %v", err)
	}
	if mixed.Steps[0].X != 120 || mixed.Steps[0].Y != 100 || mixed.Steps[0].ScreenW != 3360 {
		t.Fatalf("step 0 unexpected: %+v", mixed.Steps[0])
	}
	if mixed.Steps[1].X != 500 || mixed.Steps[1].Y != 400 || mixed.Steps[1].ScreenW != 1920 {
		t.Fatalf("step 1 should preserve pre-normalized coordinates, got %+v", mixed.Steps[1])
	}
}

func TestWebUISecurityHeadersCookieAndAllFields(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	ui, err := NewWebUI(mgr, nil)
	if err != nil {
		t.Fatalf("NewWebUI: %v", err)
	}
	if err := ui.Start(); err != nil {
		t.Fatalf("ui.Start: %v", err)
	}
	defer ui.Close()

	h := ui.Handler()
	boundHost := strings.TrimPrefix(ui.URL(), "http://")
	boundHost, _, _ = strings.Cut(boundHost, "/")

	// 1. Reject DNS rebinding Host header when listener is active.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example/?token="+ui.Token(), nil)
	req.Host = "evil.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched Host header, got %d", rec.Code)
	}

	// 2. Reject cross-origin Origin header.
	req = httptest.NewRequest(http.MethodPost, "http://"+boundHost+"/api/reload", nil)
	req.Host = boundHost
	req.Header.Set("Origin", "http://evil.example")
	req.Header.Set("X-Session-Token", ui.Token())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Origin header, got %d", rec.Code)
	}

	// 3. Valid GET /?token=... sets security headers + HttpOnly SameSite=Strict cookie;
	// cookie works for GET / (browser refresh), but NOT for POST /api/config (CSRF safety).
	req = httptest.NewRequest(http.MethodGet, "http://"+boundHost+"/?token="+ui.Token(), nil)
	req.Host = boundHost
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on index, got %d", rec.Code)
	}
	for _, hdr := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy", "Cache-Control"} {
		if rec.Header().Get(hdr) == "" {
			t.Fatalf("missing security header %s", hdr)
		}
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected single HttpOnly SameSite=Strict cookie, got %+v", cookies)
	}

	// Refresh GET / using only the cookie succeeds.
	req = httptest.NewRequest(http.MethodGet, "http://"+boundHost+"/", nil)
	req.Host = boundHost
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on cookie-authenticated GET /, got %d", rec.Code)
	}

	// POST /api/config with ONLY cookie (no X-Session-Token) must fail with 401.
	req = httptest.NewRequest(http.MethodPost, "http://"+boundHost+"/api/config", strings.NewReader(`{}`))
	req.Host = boundHost
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on cookie-only POST /api/config, got %d", rec.Code)
	}

	// 4. CDPAllowDomains, AuditCapacity, and pattern trimming round-trip cleanly.
	cfgIn := policy.DefaultConfig()
	cfgIn.CDPAllowDomains = []string{"  github.com ", "", "localhost"}
	cfgIn.AuditCapacity = 250
	b, _ := json.Marshal(cfgIn)
	req = httptest.NewRequest(http.MethodPost, "http://"+boundHost+"/api/config", bytes.NewReader(b))
	req.Host = boundHost
	req.Header.Set("X-Session-Token", ui.Token())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config failed: %d %s", rec.Code, rec.Body.String())
	}
	saved := mgr.Config()
	if len(saved.CDPAllowDomains) != 2 || saved.CDPAllowDomains[0] != "github.com" || saved.AuditCapacity != 250 {
		t.Fatalf("unexpected saved config: domains=%v auditCap=%d", saved.CDPAllowDomains, saved.AuditCapacity)
	}

	// 5. Oversized POST body (> 1 MiB) is rejected with 400.
	huge := `{"exec_deny_patterns":["` + strings.Repeat("x", webUIMaxBodyBytes+1024) + `"]}`
	req = httptest.NewRequest(http.MethodPost, "http://"+boundHost+"/api/config", strings.NewReader(huge))
	req.Host = boundHost
	req.Header.Set("X-Session-Token", ui.Token())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized POST body, got %d", rec.Code)
	}
}

func TestControlSocketSafetyAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	// 1. Refuse to clobber a regular file at sockPath.
	regularFile := filepath.Join(dir, "not-a-sock")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := StartControlServer(regularFile, mgr, nil, nil); err == nil {
		t.Fatal("expected StartControlServer to refuse overwriting regular file")
	}

	// 2. Refuse to hijack an already-listening control socket.
	sockPath := filepath.Join(dir, "tether.sock")
	srv1, err := StartControlServer(sockPath, mgr, nil, nil)
	if err != nil {
		t.Fatalf("StartControlServer 1: %v", err)
	}
	defer srv1.Close()

	fi, err := os.Stat(sockPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket mode 0600, got info=%v err=%v", fi, err)
	}

	if _, err := StartControlServer(sockPath, mgr, nil, nil); err == nil {
		t.Fatal("expected second StartControlServer on live socket to fail")
	}

	// 3. Oversized request line returns structured error instead of silent hang.
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(strings.Repeat("a", 300*1024) + "\n"))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("ReadBytes after oversized line: %v", err)
	}
	var resp ControlResponse
	if err := json.Unmarshal(line, &resp); err != nil || resp.OK || !strings.Contains(resp.Error, "too large") {
		t.Fatalf("expected too-large error response, got %+v (err=%v)", resp, err)
	}

	// 4. Close is idempotent and unblocks RunWithOptions cleanly.
	if err := srv1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := srv1.Close(); err != nil {
		t.Fatalf("second Close should be nil, got: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	runSock := filepath.Join(dir, "run.sock")
	go func() {
		done <- RunWithOptions(ctx, Options{
			ConfigPath: cfgPath,
			SocketPath: runSock,
			SkipDBus:   true,
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(runSock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunWithOptions returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunWithOptions did not exit after ctx cancel")
	}
}

func readSSEEvent(t *testing.T, br *bufio.Reader) (event, data string) {
	t.Helper()
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE line: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" || data != "" {
				return event, data
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "event:"); ok {
			event = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = strings.TrimSpace(v)
		}
	}
}

func TestWebUISSEAndPause(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var changed atomic.Int32
	ui, err := NewWebUI(mgr, func() { changed.Add(1) })
	if err != nil {
		t.Fatalf("NewWebUI: %v", err)
	}
	if err := ui.Start(); err != nil {
		t.Fatalf("ui.Start: %v", err)
	}
	defer ui.Close()

	baseURL, _, _ := strings.Cut(ui.URL(), "/?")

	// 1. Unauthenticated SSE request must fail with 401.
	resp, err := http.Get(baseURL + "/api/events")
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/events, got %d", resp.StatusCode)
	}

	// 2. Authenticated SSE stream receives initial state, POST /api/pause updates, and audit events.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events?token="+ui.Token(), nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/events, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", ct)
	}

	br := bufio.NewReader(sseResp.Body)
	ev, data := readSSEEvent(t, br)
	if ev != "state" {
		t.Fatalf("expected initial state event, got %q (%s)", ev, data)
	}
	var initCfg policy.Config
	if err := json.Unmarshal([]byte(data), &initCfg); err != nil || initCfg.Paused {
		t.Fatalf("unexpected initial state payload: err=%v cfg=%+v", err, initCfg)
	}

	// POST /api/pause with explicit paused=true.
	pReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/pause", strings.NewReader(`{"paused":true}`))
	pReq.Header.Set("X-Session-Token", ui.Token())
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil {
		t.Fatalf("POST /api/pause: %v", err)
	}
	var pausedCfg policy.Config
	_ = json.NewDecoder(pResp.Body).Decode(&pausedCfg)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || !pausedCfg.Paused {
		t.Fatalf("expected paused=true after POST /api/pause, status=%d cfg=%+v", pResp.StatusCode, pausedCfg)
	}

	ev, data = readSSEEvent(t, br)
	if ev != "state" {
		t.Fatalf("expected state event after pause, got %q", ev)
	}
	var sseCfg policy.Config
	if err := json.Unmarshal([]byte(data), &sseCfg); err != nil || !sseCfg.Paused {
		t.Fatalf("expected paused=true in SSE state event, got err=%v cfg=%+v", err, sseCfg)
	}

	// POST /api/pause with empty body toggles back to false.
	tReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/pause", nil)
	tReq.Header.Set("X-Session-Token", ui.Token())
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil {
		t.Fatalf("POST /api/pause toggle: %v", err)
	}
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on toggle /api/pause, got %d", tResp.StatusCode)
	}

	ev, data = readSSEEvent(t, br)
	if ev != "state" {
		t.Fatalf("expected state event after toggle, got %q", ev)
	}
	if err := json.Unmarshal([]byte(data), &sseCfg); err != nil || sseCfg.Paused {
		t.Fatalf("expected paused=false after toggle, got err=%v cfg=%+v", err, sseCfg)
	}

	// PublishAudit pushes live audit event over SSE.
	ui.PublishAudit(policy.AuditEntry{
		Timestamp: time.Now().UTC(),
		Tool:      "exec",
		Action:    "uname -a",
		Allowed:   true,
	})
	ev, data = readSSEEvent(t, br)
	if ev != "audit" {
		t.Fatalf("expected audit event, got %q", ev)
	}
	var entry policy.AuditEntry
	if err := json.Unmarshal([]byte(data), &entry); err != nil || entry.Tool != "exec" || entry.Action != "uname -a" || !entry.Allowed {
		t.Fatalf("unexpected SSE audit entry: err=%v entry=%+v", err, entry)
	}

	// Verify HTML includes EventSource, /api/events, and Pause toggle button.
	idxResp, err := http.Get(ui.URL())
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	var htmlBuf bytes.Buffer
	_, _ = htmlBuf.ReadFrom(idxResp.Body)
	_ = idxResp.Body.Close()
	html := htmlBuf.String()
	for _, needle := range []string{"EventSource", "/api/events", "btn_pause", "/api/pause", "latency_badge", "dirty_badge", "audit_search", "audit_decision", "audit_count"} {
		if !strings.Contains(html, needle) {
			t.Fatalf("expected WebUI HTML to contain %q", needle)
		}
	}
}

func TestControlSocketPauseResumeStatusAndAuditSSE(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sockPath := filepath.Join(dir, "tether.sock")

	mgr, err := policy.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	ui, err := NewWebUI(mgr, nil)
	if err != nil {
		t.Fatalf("NewWebUI: %v", err)
	}
	if err := ui.Start(); err != nil {
		t.Fatalf("ui.Start: %v", err)
	}
	defer ui.Close()

	srv, err := StartControlServer(sockPath, mgr, nil, ui.PublishState)
	if err != nil {
		t.Fatalf("StartControlServer: %v", err)
	}
	defer srv.Close()
	srv.SetOnAuditEntry(ui.PublishAudit)

	baseURL, _, _ := strings.Cut(ui.URL(), "/?")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events?token="+ui.Token(), nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer sseResp.Body.Close()
	br := bufio.NewReader(sseResp.Body)
	if ev, _ := readSSEEvent(t, br); ev != "state" {
		t.Fatalf("expected initial state event, got %q", ev)
	}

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

	// 1. status initially unpaused.
	rStatus := call(ControlRequest{Op: "status"})
	if !rStatus.OK || rStatus.Config == nil || rStatus.Config.Paused {
		t.Fatalf("expected unpaused status, got %+v", rStatus)
	}

	// 2. pause sets Paused=true and pushes state SSE event.
	rPause := call(ControlRequest{Op: "pause"})
	if !rPause.OK || rPause.Config == nil || !rPause.Config.Paused {
		t.Fatalf("expected paused=true after pause op, got %+v", rPause)
	}
	ev, data := readSSEEvent(t, br)
	if ev != "state" {
		t.Fatalf("expected state event after socket pause, got %q", ev)
	}
	var cfg policy.Config
	if err := json.Unmarshal([]byte(data), &cfg); err != nil || !cfg.Paused {
		t.Fatalf("expected paused=true on SSE, got err=%v cfg=%+v", err, cfg)
	}

	// 3. status reflects paused=true.
	rStatus = call(ControlRequest{Op: "status"})
	if !rStatus.OK || rStatus.Config == nil || !rStatus.Config.Paused {
		t.Fatalf("expected paused status, got %+v", rStatus)
	}

	// 4. resume sets Paused=false and pushes state SSE event.
	rResume := call(ControlRequest{Op: "resume"})
	if !rResume.OK || rResume.Config == nil || rResume.Config.Paused {
		t.Fatalf("expected paused=false after resume op, got %+v", rResume)
	}
	ev, data = readSSEEvent(t, br)
	if ev != "state" {
		t.Fatalf("expected state event after socket resume, got %q", ev)
	}
	if err := json.Unmarshal([]byte(data), &cfg); err != nil || cfg.Paused {
		t.Fatalf("expected paused=false on SSE, got err=%v cfg=%+v", err, cfg)
	}

	// 5. record_audit over socket pushes audit SSE event.
	rAudit := call(ControlRequest{
		Op:      "record_audit",
		Tool:    "cdp",
		Action:  "navigate https://example.com",
		Allowed: true,
	})
	if !rAudit.OK {
		t.Fatalf("record_audit failed: %+v", rAudit)
	}
	ev, data = readSSEEvent(t, br)
	if ev != "audit" {
		t.Fatalf("expected audit event after record_audit, got %q", ev)
	}
	var entry policy.AuditEntry
	if err := json.Unmarshal([]byte(data), &entry); err != nil || entry.Tool != "cdp" || !entry.Allowed {
		t.Fatalf("unexpected SSE audit entry: err=%v entry=%+v", err, entry)
	}
}
