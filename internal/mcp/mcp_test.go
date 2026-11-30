package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPRoundTrip(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec","arguments":{"command":"echo","args":["mcp_ok"]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"input_type","arguments":{"text":"ab","dry_run":true}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := NewServer()
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	// Verify initialize response
	var initResp rpcResponse
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil || initResp.Error != nil {
		t.Fatalf("initialize error: %v, %s", err, lines[0])
	}

	// Verify tools/list contains exec and cdp_eval
	if !strings.Contains(lines[1], `"exec"`) || !strings.Contains(lines[1], `"cdp_eval"`) {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}

	// Verify exec output
	if !strings.Contains(lines[2], "mcp_ok") {
		t.Fatalf("exec tool output missing mcp_ok: %s", lines[2])
	}

	// Verify input_type dry_run
	if !strings.Contains(lines[3], `\"dry_run\":true`) {
		t.Fatalf("input_type dry_run output unexpected: %s", lines[3])
	}

	// Verify unknown tool sets isError:true
	if !strings.Contains(lines[4], `"isError":true`) {
		t.Fatalf("expected isError:true for unknown tool: %s", lines[4])
	}
}
