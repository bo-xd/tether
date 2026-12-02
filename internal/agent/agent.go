// Package agent implements a tight, in-process desktop/browser control loop
// that bypasses stdio MCP serialization and keeps a rolling observation window
// for low-latency continuous execution against any OpenAI-compatible LLM API.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"tether/internal/mcp"
)

const defaultSystemPrompt = `You are a fast, continuous desktop and browser control agent powered by tether.
Rules:
1. For web tasks: check cdp_targets first (or call cdp_launch). Drive pages via cdp_sequence, cdp_navigate(wait_until="load"), cdp_dom_summary, cdp_type(submit=true), cdp_click, cdp_wait. Never hijack the user's mouse/keyboard when CDP works.
2. For native apps: prefer a11y_tree + a11y_act before /dev/uinput.
3. When /dev/uinput is required: use input_sequence with fast=true, expect_window, capture_after=true, wait_change=true so act+settle+screenshot runs in one step.
4. Keep responses minimal and act immediately until the goal is complete, then summarize concisely.`

// Config configures the standalone in-process agent loop.
type Config struct {
	BaseURL   string
	APIKey    string
	Model     string
	MaxSteps  int
	MaxImages int
	HTTP      *http.Client
	Log       io.Writer
}

// ResolveConfigFromEnv populates missing Config fields from standard environment variables.
func ResolveConfigFromEnv(cfg Config) Config {
	if strings.TrimSpace(cfg.APIKey) == "" {
		for _, k := range []string{"TETHER_LLM_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				cfg.APIKey = v
				break
			}
		}
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		if v := strings.TrimSpace(os.Getenv("TETHER_LLM_BASE_URL")); v != "" {
			cfg.BaseURL = v
		} else if v := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); v != "" {
			cfg.BaseURL = v
		} else if os.Getenv("GEMINI_API_KEY") != "" && os.Getenv("OPENAI_API_KEY") == "" {
			cfg.BaseURL = "https://generativelanguage.googleapis.com/v1beta/openai"
		} else {
			cfg.BaseURL = "https://api.openai.com/v1"
		}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if strings.TrimSpace(cfg.Model) == "" {
		if v := strings.TrimSpace(os.Getenv("TETHER_LLM_MODEL")); v != "" {
			cfg.Model = v
		} else if strings.Contains(cfg.BaseURL, "generativelanguage.googleapis.com") {
			cfg.Model = "gemini-2.5-flash"
		} else {
			cfg.Model = "gpt-4o-mini"
		}
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 25
	}
	if cfg.MaxImages <= 0 {
		cfg.MaxImages = 2
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	return cfg
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	isImageObs bool
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatRequest struct {
	Model    string           `json:"model"`
	Messages []chatMessage    `json:"messages"`
	Tools    []map[string]any `json:"tools,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Run executes goal in a tight in-process loop using srv's tools directly.
func Run(ctx context.Context, srv *mcp.Server, cfg Config, goal string) (string, error) {
	if srv == nil {
		return "", errors.New("agent: nil mcp server")
	}
	if strings.TrimSpace(goal) == "" {
		return "", errors.New("agent: empty goal")
	}
	cfg = ResolveConfigFromEnv(cfg)
	if cfg.APIKey == "" && !isLocalURL(cfg.BaseURL) {
		return "", errors.New("agent: API key required (set TETHER_LLM_API_KEY, OPENAI_API_KEY, or GEMINI_API_KEY)")
	}

	tools := srv.OpenAITools()
	msgs := []chatMessage{
		{Role: "system", Content: defaultSystemPrompt},
		{Role: "user", Content: goal},
	}

	for step := 1; step <= cfg.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		pruned := pruneImages(msgs, cfg.MaxImages)
		respMsg, err := callChatCompletions(ctx, cfg, chatRequest{
			Model:    cfg.Model,
			Messages: pruned,
			Tools:    tools,
		})
		if err != nil {
			return "", err
		}

		msgs = append(msgs, respMsg)
		if len(respMsg.ToolCalls) == 0 {
			if s, ok := respMsg.Content.(string); ok {
				return s, nil
			}
			return "", nil
		}

		for _, tc := range respMsg.ToolCalls {
			start := time.Now()
			rawArgs := json.RawMessage(tc.Function.Arguments)
			if len(strings.TrimSpace(tc.Function.Arguments)) == 0 {
				rawArgs = json.RawMessage("{}")
			}
			text, imgB64, mime, isErr := srv.CallToolDirect(ctx, tc.Function.Name, rawArgs)
			if cfg.Log != nil {
				status := "ok"
				if isErr {
					status = "err"
				}
				fmt.Fprintf(cfg.Log, "[step %d] %s -> %s (%dms)\n", step, tc.Function.Name, status, time.Since(start).Milliseconds())
			}
			if text == "" && isErr {
				text = "tool error"
			}
			msgs = append(msgs, chatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    text,
			})
			if imgB64 != "" {
				if mime == "" {
					mime = "image/jpeg"
				}
				msgs = append(msgs, chatMessage{
					Role:       "user",
					isImageObs: true,
					Content: []map[string]any{
						{"type": "text", "text": "Latest screen observation:"},
						{"type": "image_url", "image_url": map[string]any{"url": "data:" + mime + ";base64," + imgB64}},
					},
				})
			}
		}
	}

	return "", fmt.Errorf("agent: reached max steps (%d) without completion", cfg.MaxSteps)
}

func pruneImages(msgs []chatMessage, keep int) []chatMessage {
	if keep <= 0 {
		keep = 1
	}
	var imgIndices []int
	for i, m := range msgs {
		if m.isImageObs {
			imgIndices = append(imgIndices, i)
		}
	}
	if len(imgIndices) <= keep {
		return msgs
	}
	drop := make(map[int]bool, len(imgIndices)-keep)
	for _, idx := range imgIndices[:len(imgIndices)-keep] {
		drop[idx] = true
	}
	out := make([]chatMessage, 0, len(msgs))
	for i, m := range msgs {
		if drop[i] {
			out = append(out, chatMessage{Role: "user", Content: "[previous screenshot omitted]"})
			continue
		}
		out = append(out, m)
	}
	return out
}

func callChatCompletions(ctx context.Context, cfg Config, reqBody chatRequest) (chatMessage, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return chatMessage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return chatMessage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := cfg.HTTP.Do(req)
	if err != nil {
		return chatMessage{}, fmt.Errorf("agent: request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return chatMessage{}, err
	}
	var parsed chatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return chatMessage{}, fmt.Errorf("agent: decode response (%d): %w", resp.StatusCode, err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return chatMessage{}, fmt.Errorf("agent: API error (%d): %s", resp.StatusCode, parsed.Error.Message)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return chatMessage{}, fmt.Errorf("agent: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if len(parsed.Choices) == 0 {
		return chatMessage{}, errors.New("agent: empty choices in response")
	}
	return parsed.Choices[0].Message, nil
}

func isLocalURL(raw string) bool {
	l := strings.ToLower(raw)
	return strings.HasPrefix(l, "http://127.0.0.1") || strings.HasPrefix(l, "http://localhost")
}
