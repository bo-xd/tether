package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"tether/internal/mcp"
	"tether/internal/policy"
)

func TestAgentLoopAndImagePruning(t *testing.T) {
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	srv := mcp.NewServerWithPolicy(pm)
	srv.TraySocket = ""
	defer srv.Close()

	var turn atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{
					map[string]any{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{
								map[string]any{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "exec",
										"arguments": `{"command":"echo","args":["agent_ok"]}`,
									},
								},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{
				map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "done: agent_ok",
					},
				},
			},
		})
	}))
	defer api.Close()

	var logs bytes.Buffer
	out, err := Run(context.Background(), srv, Config{
		BaseURL: api.URL,
		APIKey:  "test-key",
		Model:   "test-model",
		Log:     &logs,
	}, "echo agent_ok")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != "done: agent_ok" {
		t.Fatalf("unexpected output: %q", out)
	}
	if !strings.Contains(logs.String(), "[step 1] exec -> ok") {
		t.Fatalf("expected step log, got %q", logs.String())
	}

	// Verify pruneImages keeps only last N image observations.
	msgs := []chatMessage{
		{Role: "user", isImageObs: true, Content: "img1"},
		{Role: "user", isImageObs: true, Content: "img2"},
		{Role: "user", isImageObs: true, Content: "img3"},
	}
	pruned := pruneImages(msgs, 1)
	if pruned[0].Content != "[previous screenshot omitted]" || pruned[1].Content != "[previous screenshot omitted]" || pruned[2].Content != "img3" {
		t.Fatalf("unexpected prune result: %+v", pruned)
	}
}
