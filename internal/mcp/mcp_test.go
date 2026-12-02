package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tether/internal/a11y"
	"tether/internal/policy"
	"tether/internal/screen"
)

func TestMCPRoundTripAndPolicy(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec","arguments":{"command":"echo","args":["mcp_ok"]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"exec","arguments":{"command":"sudo rm -rf /"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"input_sequence","arguments":{"steps":[{"action":"type","text":"ab"},{"action":"click","button":"left"}],"dry_run":true}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"input_click_at","arguments":{"x":100,"y":200,"screen_w":1920,"screen_h":1080,"dry_run":true}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := NewServerWithPolicy(pm)
	srv.TraySocket = "" // disable socket in unit test
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 responses, got %d:\n%s", len(lines), out.String())
	}
	byID := make(map[string]string, len(lines))
	for _, line := range lines {
		var r rpcResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		byID[string(r.ID)] = line
	}

	var initResp rpcResponse
	if err := json.Unmarshal([]byte(byID["1"]), &initResp); err != nil || initResp.Error != nil {
		t.Fatalf("initialize error: %v, %s", err, byID["1"])
	}
	if !strings.Contains(byID["2"], `"input_sequence"`) || !strings.Contains(byID["2"], `"cdp_dom_summary"`) || !strings.Contains(byID["2"], `"screen_capture"`) || !strings.Contains(byID["2"], `"clipboard_get"`) {
		t.Fatalf("tools/list missing new tools: %s", byID["2"])
	}
	if !strings.Contains(byID["3"], "mcp_ok") {
		t.Fatalf("exec output missing mcp_ok: %s", byID["3"])
	}
	if !strings.Contains(byID["4"], `"isError":true`) || !strings.Contains(byID["4"], "policy denied") {
		t.Fatalf("expected policy denial for sudo rm -rf: %s", byID["4"])
	}
	if !strings.Contains(byID["5"], `\"dry_run\":true`) || !strings.Contains(byID["5"], `\"events\":12`) {
		t.Fatalf("input_sequence dry_run unexpected: %s", byID["5"])
	}
	if !strings.Contains(byID["6"], `\"dry_run\":true`) || !strings.Contains(byID["6"], `\"events\":61`) {
		t.Fatalf("input_click_at dry_run unexpected: %s", byID["6"])
	}
	if !strings.Contains(byID["7"], `"isError":true`) {
		t.Fatalf("expected isError:true for unknown tool: %s", byID["7"])
	}
}

func TestMCPPausedPolicy(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) { c.Paused = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	var out bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"input_type","arguments":{"text":"hi","dry_run":true}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), "paused") || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("expected paused denial, got %s", out.String())
	}
}

func TestImageToolResult(t *testing.T) {
	res := imageTool(`{"width":100}`, "AQID", "image/jpeg")
	if len(res.Content) != 2 {
		t.Fatalf("expected 2 content items, got %d", len(res.Content))
	}
	if res.Content[0].Type != "text" || res.Content[1].Type != "image" {
		t.Fatalf("unexpected content types: %+v", res.Content)
	}
	if res.Content[1].Data != "AQID" || res.Content[1].MimeType != "image/jpeg" {
		t.Fatalf("unexpected image item: %+v", res.Content[1])
	}
}

func TestMCPMalformedArgumentsRejected(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""

	// All optional-arg handlers must reject malformed JSON or wrong field types
	// rather than silently ignoring them.
	cases := []struct {
		name string
		args json.RawMessage
	}{
		{"hypr_workspaces", json.RawMessage(`{"verbose":"not_a_bool"}`)},
		{"hypr_clients", json.RawMessage(`{bad`)},
		{"cdp_targets", json.RawMessage(`{"verbose":123}`)},
		{"cdp_targets", json.RawMessage(`{bad`)},
		{"a11y_tree", json.RawMessage(`{"max_depth":"ten"}`)},
		{"a11y_tree", json.RawMessage(`{bad`)},
		{"cdp_dom_summary", json.RawMessage(`{"target_id":123}`)},
		{"screen_capture", json.RawMessage(`{"quality":"high"}`)},
		{"input_click", json.RawMessage(`{"button":123}`)},
		{"clipboard_get", json.RawMessage(`{bad`)},
	}

	for _, tc := range cases {
		res := srv.callTool(context.Background(), toolCallParams{
			Name:      tc.name,
			Arguments: tc.args,
		})
		if !res.IsError {
			t.Fatalf("%s with %s: expected IsError=true, got %+v", tc.name, string(tc.args), res)
		}
	}
}

func TestMCPCDPTargetsAndOmittedArgs(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_, _ = w.Write([]byte(`[{"id":"p1","title":"Tab","type":"page","url":"https://example.com","webSocketDebuggerUrl":""}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdpSrv.Close()

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	srv.CDPBaseURL = cdpSrv.URL

	// cdp_targets with omitted arguments should succeed.
	res := srv.callTool(context.Background(), toolCallParams{Name: "cdp_targets"})
	if res.IsError {
		t.Fatalf("cdp_targets with omitted args failed: %+v", res)
	}
	if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, `"id":"p1"`) {
		t.Fatalf("unexpected cdp_targets output: %+v", res)
	}

	// cdp_dom_summary with omitted arguments should proceed to target resolution (not fail JSON unmarshal).
	res = srv.callTool(context.Background(), toolCallParams{Name: "cdp_dom_summary"})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "no websocket debugger url") {
		t.Fatalf("expected target resolution error (no websocket debugger url), got: %+v", res)
	}
}

func TestMCPCDPTargetURLPolicy(t *testing.T) {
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

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer cdpSrv.Close()

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	srv.CDPBaseURL = cdpSrv.URL

	tools := []struct {
		name  string
		extra string
	}{
		{"cdp_eval", `"expression":"1+1"`},
		{"cdp_dom_summary", ``},
		{"cdp_screenshot", `"format":"png"`},
	}

	for _, tool := range tools {
		for _, targetID := range []string{"denied", "unallowed", "empty"} {
			args := `{"target_id":"` + targetID + `"`
			if tool.extra != "" {
				args += `,` + tool.extra
			}
			args += `}`
			res := srv.callTool(context.Background(), toolCallParams{
				Name:      tool.name,
				Arguments: json.RawMessage(args),
			})
			if !res.IsError || !strings.Contains(res.Content[0].Text, "policy denied") {
				t.Fatalf("%s target_id=%s: expected policy denied, got %+v", tool.name, targetID, res)
			}
		}

		for _, wsURL := range []string{
			"ws://127.0.0.1:1/devtools/page/denied",
			"ws://127.0.0.1:1/devtools/page/unallowed",
			"ws://127.0.0.1:1/devtools/page/unknown",
		} {
			args := `{"ws_url":"` + wsURL + `"`
			if tool.extra != "" {
				args += `,` + tool.extra
			}
			args += `}`
			res := srv.callTool(context.Background(), toolCallParams{
				Name:      tool.name,
				Arguments: json.RawMessage(args),
			})
			if !res.IsError || !strings.Contains(res.Content[0].Text, "policy denied") {
				t.Fatalf("%s ws_url=%s: expected policy denied, got %+v", tool.name, wsURL, res)
			}
		}

		allowedArgs := `{"target_id":"allowed"`
		if tool.extra != "" {
			allowedArgs += `,` + tool.extra
		}
		allowedArgs += `}`
		res := srv.callTool(context.Background(), toolCallParams{
			Name:      tool.name,
			Arguments: json.RawMessage(allowedArgs),
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, "no websocket debugger url") {
			t.Fatalf("%s target_id=allowed: expected policy pass to ws check, got %+v", tool.name, res)
		}
	}
}

func startMockHyprSocket(t *testing.T, handler func(req string) string) {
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

func TestMCPA11yWindowDenyPolicy(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) {
		c.WindowDenyPatterns = []string{"*1password*"}
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	startMockHyprSocket(t, func(req string) string {
		if strings.Contains(req, "activewindow") {
			return `{"class":"1Password","title":"Vault"}`
		}
		return `{}`
	})

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""

	// Active window denied should block a11y_tree.
	res := srv.callTool(context.Background(), toolCallParams{Name: "a11y_tree"})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "policy denied") {
		t.Fatalf("expected active window policy denial for a11y_tree, got %+v", res)
	}

	// Denied args.App should also block a11y_tree even when active window is allowed.
	startMockHyprSocket(t, func(req string) string {
		return `{"class":"Alacritty","title":"shell"}`
	})
	res = srv.callTool(context.Background(), toolCallParams{
		Name:      "a11y_tree",
		Arguments: json.RawMessage(`{"app":"1Password"}`),
	})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "policy denied") {
		t.Fatalf("expected app policy denial for a11y_tree, got %+v", res)
	}

	// Returned nodes matching WindowDenyPatterns must be filtered out.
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

func TestMCPHyprClientsFilterError(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	startMockHyprSocket(t, func(req string) string {
		return `{}`
	})

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	res := srv.callTool(context.Background(), toolCallParams{
		Name:      "hypr_clients",
		Arguments: json.RawMessage(`{"verbose":true}`),
	})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "parse hypr clients") {
		t.Fatalf("expected FilterClients error to propagate, got %+v", res)
	}
}

func TestMCPConcurrentToolsCall(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""

	// Send a slower command before a fast command; with AllowConcurrent=true
	// both run concurrently and both responses are written cleanly.
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"command":"sleep","args":["0.15"]}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"input_type","arguments":{"text":"hi","dry_run":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"input_move","arguments":{"dx":10,"dy":5,"dry_run":true}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(lines), out.String())
	}
}

func TestMCPCDPClickAndToolDescriptions(t *testing.T) {
	defs := toolDefinitions()
	var foundCDPClick, foundSeq bool
	for _, d := range defs {
		if d.Name == "cdp_click" {
			foundCDPClick = true
		}
		if d.Name == "input_sequence" {
			foundSeq = true
			props := d.InputSchema["properties"].(map[string]any)
			steps := props["steps"].(map[string]any)
			items := steps["items"].(map[string]any)
			itemProps := items["properties"].(map[string]any)
			action := itemProps["action"].(map[string]any)
			if _, ok := action["enum"]; !ok {
				t.Fatalf("input_sequence.steps.items.properties.action missing enum")
			}
		}
		props, _ := d.InputSchema["properties"].(map[string]any)
		for k, v := range props {
			pm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if _, hasDesc := pm["description"]; !hasDesc {
				t.Fatalf("tool %s property %s missing description", d.Name, k)
			}
		}
	}
	if !foundCDPClick || !foundSeq {
		t.Fatalf("missing expected tools: cdp_click=%v input_sequence=%v", foundCDPClick, foundSeq)
	}

	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := pm.Update(func(c *policy.Config) { c.ReadOnly = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}

	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	res := srv.callTool(context.Background(), toolCallParams{
		Name:      "cdp_click",
		Arguments: json.RawMessage(`{"selector":"#submit"}`),
	})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "read-only") {
		t.Fatalf("expected read-only denial for cdp_click, got %+v", res)
	}
}

func TestMCPRequiredArgValidation(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""

	cases := []struct {
		name string
		args string
		want string
	}{
		{"exec", `{"command":"   "}`, "command is required"},
		{"hypr_dispatch", `{"dispatcher":""}`, "dispatcher is required"},
		{"cdp_navigate", `{"url":""}`, "url is required"},
		{"cdp_eval", `{"expression":"  "}`, "expression is required"},
		{"cdp_click", `{}`, "requires selector or both x and y"},
		{"cdp_type", `{"text":""}`, "text is required"},
		{"cdp_press_key", `{"key":" "}`, "key is required"},
		{"cdp_wait", `{}`, "requires selector or expression"},
		{"a11y_act", `{}`, "requires ref or both dest and path"},
	}
	for _, tc := range cases {
		res := srv.callTool(context.Background(), toolCallParams{
			Name:      tc.name,
			Arguments: json.RawMessage(tc.args),
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, tc.want) {
			t.Fatalf("%s(%s): expected error %q, got %+v", tc.name, tc.args, tc.want, res)
		}
	}
}

func TestMCPFluencyToolsAndRefs(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	srv := NewServerWithPolicy(pm)
	srv.TraySocket = ""
	defer srv.closeAll()

	defs := toolDefinitions()
	have := map[string]bool{}
	for _, d := range defs {
		have[d.Name] = true
	}
	for _, want := range []string{"input_double_click", "input_drag", "a11y_act", "cdp_type", "cdp_press_key", "cdp_scroll", "cdp_wait"} {
		if !have[want] {
			t.Fatalf("toolDefinitions missing %s", want)
		}
	}

	// Fast double-click & drag dry runs
	res := srv.callTool(context.Background(), toolCallParams{
		Name:      "input_double_click",
		Arguments: json.RawMessage(`{"button":"left","fast":true,"dry_run":true}`),
	})
	if res.IsError || !strings.Contains(res.Content[0].Text, `"dry_run":true`) {
		t.Fatalf("input_double_click dry_run failed: %+v", res)
	}

	res = srv.callTool(context.Background(), toolCallParams{
		Name:      "input_drag",
		Arguments: json.RawMessage(`{"x":10,"y":20,"x2":100,"y2":200,"screen_w":1920,"screen_h":1080,"fast":true,"dry_run":true}`),
	})
	if res.IsError || !strings.Contains(res.Content[0].Text, `"dry_run":true`) {
		t.Fatalf("input_drag dry_run failed: %+v", res)
	}

	// Element ref resolution for input_click_at
	withRefs := srv.setA11yRefs([]a11y.Node{{App: "app", Role: "button", Name: "OK", CX: 320, CY: 240}})
	if len(withRefs) != 1 || withRefs[0].Ref != "e1" {
		t.Fatalf("unexpected refs: %+v", withRefs)
	}
	res = srv.callTool(context.Background(), toolCallParams{
		Name:      "input_click_at",
		Arguments: json.RawMessage(`{"ref":"e1","screen_w":1920,"screen_h":1080,"fast":true,"dry_run":true}`),
	})
	if res.IsError || !strings.Contains(res.Content[0].Text, `"dry_run":true`) {
		t.Fatalf("input_click_at by ref failed: %+v", res)
	}

	// Unknown ref returns error
	res = srv.callTool(context.Background(), toolCallParams{
		Name:      "a11y_act",
		Arguments: json.RawMessage(`{"ref":"e99"}`),
	})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "unknown a11y ref") {
		t.Fatalf("expected unknown a11y ref error, got %+v", res)
	}

	// coord_space=screen_capture auto-scaling
	srv.setLastScreen(screen.Result{
		Width:         960,
		Height:        540,
		LogicalWidth:  1920,
		LogicalHeight: 1080,
		OriginX:       100,
		OriginY:       50,
	})
	res = srv.callTool(context.Background(), toolCallParams{
		Name:      "input_click_at",
		Arguments: json.RawMessage(`{"x":100,"y":100,"coord_space":"screen_capture","screen_w":2020,"screen_h":1130,"fast":true,"dry_run":true}`),
	})
	if res.IsError || !strings.Contains(res.Content[0].Text, `"dry_run":true`) {
		t.Fatalf("input_click_at coord_space=screen_capture failed: %+v", res)
	}
}
