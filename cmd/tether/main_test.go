package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tether/internal/a11y"
	"tether/internal/policy"
)

func TestCLIBasicsAndPolicy(t *testing.T) {
	ctx := context.Background()
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI(ctx, pm, []string{"version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("version exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "tether "+Version) {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("help exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "tray") {
		t.Fatalf("help output missing tray subcommand: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"run", "echo", "cli_ok"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("run exit %d: %s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "cli_ok" {
		t.Fatalf("unexpected run output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"run", "sudo", "rm", "-rf", "/"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected policy denial for sudo rm -rf /")
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "type", "abc"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("input dry-run exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected input dry-run output: %q", out.String())
	}
}

func TestCLIInputMoveAbsAndClickAtDryRun(t *testing.T) {
	ctx := context.Background()
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "move-abs", "500", "300", "1920", "1080"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("move-abs exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected move-abs output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "click-at", "500", "300", "1920", "1080", "left"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("click-at exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected click-at output: %q", out.String())
	}

	// Dry-run without explicit screen bounds should work even when Hyprland is unavailable.
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "click-at", "500", "300"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("click-at dry-run without bounds exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected click-at dry-run without bounds output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	seqJSON := `[{"action":"move","dx":5,"dy":5},{"action":"type","text":"hi"}]`
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "sequence", seqJSON}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("sequence exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected sequence output: %q", out.String())
	}
}

func TestCLIArgAndFlagEdgeCases(t *testing.T) {
	ctx := context.Background()
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	cases := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
		wantErr  string
	}{
		{"no args", nil, "", 0, ""},
		{"unknown subcommand", []string{"bogus"}, "", 2, "unknown subcommand"},
		{"run missing cmd", []string{"run"}, "", 2, "missing command"},
		{"run bad flag", []string{"run", "--no-such-flag"}, "", 2, ""},
		{"hypr missing subcmd", []string{"hypr"}, "", 2, "missing subcommand"},
		{"hypr unknown subcmd", []string{"hypr", "bogus"}, "", 2, "unknown subcommand"},
		{"hypr dispatch missing", []string{"hypr", "dispatch"}, "", 2, "missing dispatcher"},
		{"input missing action", []string{"input"}, "", 2, "missing action"},
		{"input unknown action", []string{"input", "bogus"}, "", 2, "unknown action"},
		{"input type missing text", []string{"input", "--dry-run", "type"}, "", 2, "missing text"},
		{"input key missing combo", []string{"input", "--dry-run", "key"}, "", 2, "missing combo"},
		{"input move bad int", []string{"input", "--dry-run", "move", "abc", "10"}, "", 2, "must be integers"},
		{"input move-abs 4 args", []string{"input", "--dry-run", "move-abs", "1", "2", "3"}, "", 2, "expected <x> <y>"},
		{"input click-at numeric 4th", []string{"input", "--dry-run", "click-at", "1", "2", "1920"}, "", 2, "expected <x> <y>"},
		{"input scroll bad int", []string{"input", "--dry-run", "scroll", "nope"}, "", 2, "must be an integer"},
		{"input sequence bad json", []string{"input", "--dry-run", "sequence", "{bad"}, "", 2, "invalid JSON"},
		{"input sequence stdin", []string{"input", "--dry-run", "sequence", "-"}, `[{"action":"click","button":"left"}]`, 0, ""},
		{"cdp missing subcmd", []string{"cdp"}, "", 2, "missing subcommand"},
		{"cdp invalid port 0", []string{"cdp", "--port", "0", "targets"}, "", 2, "invalid port"},
		{"cdp invalid port 70000", []string{"cdp", "--port", "70000", "targets"}, "", 2, "invalid port"},
		{"cdp unknown subcmd", []string{"cdp", "bogus"}, "", 2, "unknown subcommand"},
		{"cdp navigate missing url", []string{"cdp", "navigate", "tab1"}, "", 2, "missing url"},
		{"cdp eval missing expr", []string{"cdp", "eval"}, "", 2, "missing expression"},
		{"cdp screenshot missing path", []string{"cdp", "screenshot"}, "", 2, "missing output path"},
	}

	for _, tc := range cases {
		var out, errBuf bytes.Buffer
		code := runCLI(ctx, pm, tc.args, strings.NewReader(tc.stdin), &out, &errBuf)
		if code != tc.wantCode {
			t.Fatalf("%s: got exit %d, want %d (stderr: %s)", tc.name, code, tc.wantCode, errBuf.String())
		}
		if tc.wantErr != "" && !strings.Contains(errBuf.String(), tc.wantErr) {
			t.Fatalf("%s: stderr %q missing %q", tc.name, errBuf.String(), tc.wantErr)
		}
	}
}

func TestCLIHyprPausedPolicyWithoutSocket(t *testing.T) {
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) { c.Paused = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), pm, []string{"hypr", "workspaces"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "paused") {
		t.Fatalf("expected paused policy error, got code=%d stderr=%q", code, errBuf.String())
	}
}

func TestCLICDPTargetsAndVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = w.Write([]byte(`{"Browser":"Chrome/130.0"}`))
		case "/json/list":
			_, _ = w.Write([]byte(`[{"id":"p1","title":"Tab","type":"page","url":"https://example.com","webSocketDebuggerUrl":""}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port := u.Port()

	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI(context.Background(), pm, []string{"cdp", "--port", port, "version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("cdp version exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Chrome/130.0") {
		t.Fatalf("unexpected cdp version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(context.Background(), pm, []string{"cdp", "--port", port, "targets"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("cdp targets exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"id":"p1"`) {
		t.Fatalf("unexpected cdp targets output: %q", out.String())
	}
}

func TestCLICDPTargetURLPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/list" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[
			{"id":"denied","title":"Bank","type":"page","url":"https://bank.example.com/login","webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools/page/denied"},
			{"id":"unallowed","title":"Evil","type":"page","url":"https://evil.org/phish","webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools/page/unallowed"},
			{"id":"empty","title":"Blank","type":"page","url":"","webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools/page/empty"},
			{"id":"allowed","title":"App","type":"page","url":"https://app.allowed.com/home","webSocketDebuggerUrl":""}
		]`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port := u.Port()

	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) {
		c.CDPDenyPatterns = []string{"*bank*"}
		c.CDPAllowDomains = []string{"allowed.com"}
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	outPath := filepath.Join(t.TempDir(), "shot.png")
	cmds := [][]string{
		{"cdp", "--port", port, "eval"},
		{"cdp", "--port", port, "dom-summary"},
		{"cdp", "--port", port, "screenshot"},
	}

	for _, base := range cmds {
		for _, targetID := range []string{"denied", "unallowed", "empty"} {
			args := append([]string{}, base...)
			args = append(args, targetID)
			switch base[3] {
			case "eval":
				args = append(args, "1+1")
			case "screenshot":
				args = append(args, outPath)
			}
			var out, errBuf bytes.Buffer
			code := runCLI(context.Background(), pm, args, strings.NewReader(""), &out, &errBuf)
			if code != 1 || !strings.Contains(errBuf.String(), "policy denied") {
				t.Fatalf("%v target=%s: expected policy denied (code 1), got code=%d stderr=%q", base, targetID, code, errBuf.String())
			}
		}

		args := append([]string{}, base...)
		args = append(args, "allowed")
		switch base[3] {
		case "eval":
			args = append(args, "1+1")
		case "screenshot":
			args = append(args, outPath)
		}
		var out, errBuf bytes.Buffer
		code := runCLI(context.Background(), pm, args, strings.NewReader(""), &out, &errBuf)
		if code != 1 || !strings.Contains(errBuf.String(), "no websocket debugger url") {
			t.Fatalf("%v target=allowed: expected policy pass to ws check, got code=%d stderr=%q", base, code, errBuf.String())
		}
	}
}

func startMockHyprSocketCLI(t *testing.T, handler func(req string) string) {
	t.Helper()
	runtimeDir := t.TempDir()
	sig := "test-sig"
	sockDir := filepath.Join(runtimeDir, "hypr", sig)
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ln, err := net.Listen("unix", filepath.Join(sockDir, ".socket.sock"))
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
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
			buf := make([]byte, 256)
			n, _ := conn.Read(buf)
			resp := handler(string(buf[:n]))
			_, _ = conn.Write([]byte(resp))
			_ = conn.Close()
		}
	}()
}

func TestCLIA11yWindowDenyPolicy(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) {
		c.WindowDenyPatterns = []string{"*1password*"}
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	startMockHyprSocketCLI(t, func(req string) string {
		return `{"class":"1Password","title":"Vault"}`
	})

	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), pm, []string{"a11y"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "policy denied") {
		t.Fatalf("expected active window policy denial for a11y, got code=%d stderr=%q", code, errBuf.String())
	}

	startMockHyprSocketCLI(t, func(req string) string {
		return `{"class":"Alacritty","title":"shell"}`
	})
	out.Reset()
	errBuf.Reset()
	code = runCLI(context.Background(), pm, []string{"a11y", "--app", "1Password"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "policy denied") {
		t.Fatalf("expected --app policy denial for a11y, got code=%d stderr=%q", code, errBuf.String())
	}

	nodes := []a11y.Node{
		{App: "1Password", Role: "frame", Name: "Vault"},
		{App: "Firefox", Role: "frame", Name: "1Password extension"},
		{App: "Alacritty", Role: "terminal", Name: "bash"},
	}
	filtered := filterDeniedA11yNodes(pm, nodes)
	if len(filtered) != 1 || filtered[0].App != "Alacritty" {
		t.Fatalf("unexpected filtered a11y nodes: %+v", filtered)
	}
}

func TestCLIHyprClientsFilterError(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	startMockHyprSocketCLI(t, func(req string) string {
		return `{}`
	})

	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), pm, []string{"hypr", "--verbose", "clients"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "parse hypr clients") {
		t.Fatalf("expected FilterClients error to propagate, got code=%d stderr=%q", code, errBuf.String())
	}
}
