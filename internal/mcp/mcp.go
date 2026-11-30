package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"ai-control/internal/cdp"
	"ai-control/internal/hypr"
	"ai-control/internal/runner"
	"ai-control/internal/uinput"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Server is a zero-dependency JSON-RPC 2.0 stdio MCP server.
type Server struct {
	HyprBaseURL string
	CDPBaseURL  string
}

// NewServer creates an MCP server with default local endpoints.
func NewServer() *Server {
	return &Server{
		CDPBaseURL: "http://127.0.0.1:9222",
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	// Allow larger JSON payloads (e.g., base64 screenshots).
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(w)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		// Notifications have no id and expect no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		resp := s.handleRequest(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "ai-control", "version": "0.1.0"},
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolDefinitions()}}
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		res := s.callTool(ctx, params)
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) callTool(ctx context.Context, params toolCallParams) toolResult {
	switch params.Name {
	case "exec":
		var args struct {
			Command   string   `json:"command"`
			Args      []string `json:"args"`
			Shell     bool     `json:"shell"`
			Dir       string   `json:"dir"`
			TimeoutMs int      `json:"timeout_ms"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			return errTool(err)
		}
		res, err := runner.Run(ctx, runner.Request{
			Command: args.Command,
			Args:    args.Args,
			Shell:   args.Shell,
			Dir:     args.Dir,
			Timeout: time.Duration(args.TimeoutMs) * time.Millisecond,
		})
		if err != nil && !res.TimedOut {
			return errTool(err)
		}
		return jsonTool(res)

	case "hypr_workspaces", "hypr_clients", "hypr_activewindow", "hypr_monitors":
		c, err := hypr.NewClient()
		if err != nil {
			return errTool(err)
		}
		endpoint := strings.TrimPrefix(params.Name, "hypr_")
		raw, err := c.QueryJSON(ctx, endpoint)
		if err != nil {
			return errTool(err)
		}
		return okTool(string(raw))

	case "hypr_dispatch":
		var args struct {
			Dispatcher string   `json:"dispatcher"`
			Args       []string `json:"args"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			return errTool(err)
		}
		c, err := hypr.NewClient()
		if err != nil {
			return errTool(err)
		}
		if err := c.Dispatch(ctx, args.Dispatcher, args.Args...); err != nil {
			return errTool(err)
		}
		return okTool("ok")

	case "input_type", "input_key", "input_move", "input_click", "input_scroll":
		return s.callInputTool(params.Name, params.Arguments)

	case "cdp_targets":
		var args struct {
			BaseURL string `json:"base_url"`
		}
		_ = json.Unmarshal(params.Arguments, &args)
		base := args.BaseURL
		if base == "" {
			base = s.CDPBaseURL
		}
		targets, err := cdp.ListTargets(ctx, base)
		if err != nil {
			return errTool(err)
		}
		return jsonTool(targets)

	case "cdp_navigate", "cdp_eval", "cdp_screenshot":
		return s.callCDPTool(ctx, params.Name, params.Arguments)

	default:
		return errTool(fmt.Errorf("unknown tool: %s", params.Name))
	}
}

func (s *Server) callInputTool(name string, rawArgs json.RawMessage) toolResult {
	var base struct {
		DryRun bool `json:"dry_run"`
	}
	_ = json.Unmarshal(rawArgs, &base)

	dev, err := uinput.OpenVirtualDevice("ai-control-mcp", base.DryRun)
	if err != nil {
		return errTool(err)
	}
	defer dev.Close()

	switch name {
	case "input_type":
		var args struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errTool(err)
		}
		if err := dev.TypeText(args.Text); err != nil {
			return errTool(err)
		}
	case "input_key":
		var args struct {
			Combo string `json:"combo"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errTool(err)
		}
		if err := dev.KeyCombo(args.Combo); err != nil {
			return errTool(err)
		}
	case "input_move":
		var args struct {
			DX int32 `json:"dx"`
			DY int32 `json:"dy"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errTool(err)
		}
		if err := dev.MoveRel(args.DX, args.DY); err != nil {
			return errTool(err)
		}
	case "input_click":
		var args struct {
			Button string `json:"button"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errTool(err)
		}
		if err := dev.Click(args.Button); err != nil {
			return errTool(err)
		}
	case "input_scroll":
		var args struct {
			Delta int32 `json:"delta"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errTool(err)
		}
		if err := dev.Scroll(args.Delta); err != nil {
			return errTool(err)
		}
	}

	if base.DryRun {
		return jsonTool(map[string]any{"dry_run": true, "events": len(dev.Events)})
	}
	return okTool("ok")
}

func (s *Server) callCDPTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var common struct {
		WSURL      string `json:"ws_url"`
		URL        string `json:"url"`
		Expression string `json:"expression"`
	}
	if err := json.Unmarshal(rawArgs, &common); err != nil {
		return errTool(err)
	}
	if common.WSURL == "" {
		return errTool(fmt.Errorf("ws_url is required"))
	}
	conn, err := cdp.Connect(ctx, common.WSURL)
	if err != nil {
		return errTool(err)
	}
	defer conn.Close()

	switch name {
	case "cdp_navigate":
		res, err := conn.Navigate(ctx, common.URL)
		if err != nil {
			return errTool(err)
		}
		return okTool(string(res))
	case "cdp_eval":
		res, err := conn.Evaluate(ctx, common.Expression)
		if err != nil {
			return errTool(err)
		}
		return okTool(string(res))
	case "cdp_screenshot":
		b64, err := conn.Screenshot(ctx)
		if err != nil {
			return errTool(err)
		}
		return okTool(b64)
	default:
		return errTool(fmt.Errorf("unknown cdp tool: %s", name))
	}
}

func okTool(text string) toolResult {
	return toolResult{Content: []textContent{{Type: "text", Text: text}}}
}

func errTool(err error) toolResult {
	return toolResult{
		Content: []textContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

func jsonTool(v any) toolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return errTool(err)
	}
	return okTool(string(b))
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "exec",
			Description: "Execute a local command or shell script",
			InputSchema: schema(map[string]any{
				"command":    map[string]any{"type": "string"},
				"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"shell":      map[string]any{"type": "boolean"},
				"dir":        map[string]any{"type": "string"},
				"timeout_ms": map[string]any{"type": "integer"},
			}, "command"),
		},
		{Name: "hypr_workspaces", Description: "List Hyprland workspaces", InputSchema: schema(map[string]any{})},
		{Name: "hypr_clients", Description: "List Hyprland windows/clients", InputSchema: schema(map[string]any{})},
		{Name: "hypr_activewindow", Description: "Get active Hyprland window", InputSchema: schema(map[string]any{})},
		{Name: "hypr_monitors", Description: "List Hyprland monitors", InputSchema: schema(map[string]any{})},
		{
			Name:        "hypr_dispatch",
			Description: "Run a Hyprland dispatcher",
			InputSchema: schema(map[string]any{
				"dispatcher": map[string]any{"type": "string"},
				"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}, "dispatcher"),
		},
		{
			Name:        "input_type",
			Description: "Type text via /dev/uinput",
			InputSchema: schema(map[string]any{
				"text":    map[string]any{"type": "string"},
				"dry_run": map[string]any{"type": "boolean"},
			}, "text"),
		},
		{
			Name:        "input_key",
			Description: "Send key combo via /dev/uinput (e.g. ctrl+c)",
			InputSchema: schema(map[string]any{
				"combo":   map[string]any{"type": "string"},
				"dry_run": map[string]any{"type": "boolean"},
			}, "combo"),
		},
		{
			Name:        "input_move",
			Description: "Move mouse relatively via /dev/uinput",
			InputSchema: schema(map[string]any{
				"dx":      map[string]any{"type": "integer"},
				"dy":      map[string]any{"type": "integer"},
				"dry_run": map[string]any{"type": "boolean"},
			}, "dx", "dy"),
		},
		{
			Name:        "input_click",
			Description: "Click mouse button via /dev/uinput",
			InputSchema: schema(map[string]any{
				"button":  map[string]any{"type": "string"},
				"dry_run": map[string]any{"type": "boolean"},
			}),
		},
		{
			Name:        "input_scroll",
			Description: "Scroll mouse wheel via /dev/uinput",
			InputSchema: schema(map[string]any{
				"delta":   map[string]any{"type": "integer"},
				"dry_run": map[string]any{"type": "boolean"},
			}, "delta"),
		},
		{
			Name:        "cdp_targets",
			Description: "List Chrome CDP targets",
			InputSchema: schema(map[string]any{
				"base_url": map[string]any{"type": "string"},
			}),
		},
		{
			Name:        "cdp_navigate",
			Description: "Navigate a Chrome CDP target",
			InputSchema: schema(map[string]any{
				"ws_url": map[string]any{"type": "string"},
				"url":    map[string]any{"type": "string"},
			}, "ws_url", "url"),
		},
		{
			Name:        "cdp_eval",
			Description: "Evaluate JS in a Chrome CDP target",
			InputSchema: schema(map[string]any{
				"ws_url":     map[string]any{"type": "string"},
				"expression": map[string]any{"type": "string"},
			}, "ws_url", "expression"),
		},
		{
			Name:        "cdp_screenshot",
			Description: "Capture base64 PNG screenshot from a Chrome CDP target",
			InputSchema: schema(map[string]any{
				"ws_url": map[string]any{"type": "string"},
			}, "ws_url"),
		},
	}
}
