package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"tether/internal/policy"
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

	var initResp rpcResponse
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil || initResp.Error != nil {
		t.Fatalf("initialize error: %v, %s", err, lines[0])
	}
	if !strings.Contains(lines[1], `"input_sequence"`) || !strings.Contains(lines[1], `"cdp_dom_summary"`) || !strings.Contains(lines[1], `"screen_capture"`) || !strings.Contains(lines[1], `"clipboard_get"`) {
		t.Fatalf("tools/list missing new tools: %s", lines[1])
	}
	if !strings.Contains(lines[2], "mcp_ok") {
		t.Fatalf("exec output missing mcp_ok: %s", lines[2])
	}
	if !strings.Contains(lines[3], `"isError":true`) || !strings.Contains(lines[3], "policy denied") {
		t.Fatalf("expected policy denial for sudo rm -rf: %s", lines[3])
	}
	if !strings.Contains(lines[4], `\"dry_run\":true`) || !strings.Contains(lines[4], `\"events\":12`) {
		t.Fatalf("input_sequence dry_run unexpected: %s", lines[4])
	}
	if !strings.Contains(lines[5], `\"dry_run\":true`) || !strings.Contains(lines[5], `\"events\":61`) {
		t.Fatalf("input_click_at dry_run unexpected: %s", lines[5])
	}
	if !strings.Contains(lines[6], `"isError":true`) {
		t.Fatalf("expected isError:true for unknown tool: %s", lines[6])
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
