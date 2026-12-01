package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tether/internal/a11y"
	"tether/internal/cdp"
	"tether/internal/hypr"
	"tether/internal/policy"
	"tether/internal/runner"
	"tether/internal/screen"
	"tether/internal/tray"
	"tether/internal/uinput"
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
	Content []contentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type contentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// Server is a zero-dependency JSON-RPC 2.0 stdio MCP server with policy enforcement.
type Server struct {
	Policy     *policy.Manager
	CDPBaseURL string
	TraySocket string

	kbdMu  sync.Mutex
	ptrMu  sync.Mutex
	kbdDev *uinput.Device
	ptrDev *uinput.Device
}

func (s *Server) closeUinput() {
	s.kbdMu.Lock()
	s.ptrMu.Lock()
	defer s.ptrMu.Unlock()
	defer s.kbdMu.Unlock()
	if s.kbdDev != nil {
		_ = s.kbdDev.Close()
		s.kbdDev = nil
	}
	if s.ptrDev != nil {
		_ = s.ptrDev.Close()
		s.ptrDev = nil
	}
}

// NewServer creates an MCP server backed by ~/.config/tether/config.json.
func NewServer() (*Server, error) {
	pm, err := policy.LoadOrCreate("")
	if err != nil {
		return nil, err
	}
	return NewServerWithPolicy(pm), nil
}

// NewServerWithPolicy creates an MCP server using the provided policy.Manager.
func NewServerWithPolicy(pm *policy.Manager) *Server {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return &Server{
		Policy:     pm,
		CDPBaseURL: "http://127.0.0.1:9222",
		TraySocket: filepath.Join(runtimeDir, "tether.sock"),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	defer s.closeUinput()
	var wg sync.WaitGroup
	defer wg.Wait()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(w)
	var encMu sync.Mutex

	writeResp := func(resp rpcResponse) error {
		encMu.Lock()
		defer encMu.Unlock()
		return enc.Encode(resp)
	}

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
			_ = writeResp(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		if req.Method == "tools/call" && s.policyConfig().AllowConcurrent {
			wg.Add(1)
			go func(r rpcRequest) {
				defer wg.Done()
				resp := s.handleRequest(ctx, r)
				_ = writeResp(resp)
			}(req)
			continue
		}
		resp := s.handleRequest(ctx, req)
		if err := writeResp(resp); err != nil {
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
				"serverInfo":      map[string]any{"name": "tether", "version": "0.2.0"},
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
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: s.callTool(ctx, params)}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) callTool(ctx context.Context, params toolCallParams) toolResult {
	if s.Policy != nil {
		_, _ = s.Policy.ReloadIfChanged()
	}

	switch params.Name {
	case "exec":
		return s.callExec(ctx, params.Arguments)

	case "hypr_workspaces", "hypr_clients", "hypr_activewindow", "hypr_monitors":
		return s.callHyprQuery(ctx, params.Name, params.Arguments)

	case "hypr_dispatch":
		return s.callHyprDispatch(ctx, params.Arguments)

	case "input_type", "input_key", "input_move", "input_click", "input_click_at", "input_scroll", "input_sequence":
		return s.callInputTool(ctx, params.Name, params.Arguments)

	case "screen_capture":
		return s.callScreenCapture(ctx, params.Arguments)

	case "a11y_tree":
		return s.callA11yTree(ctx, params.Arguments)

	case "clipboard_get", "clipboard_set":
		return s.callClipboard(ctx, params.Name, params.Arguments)

	case "cdp_targets":
		return s.callCDPTargets(ctx, params.Arguments)

	case "cdp_navigate", "cdp_eval", "cdp_screenshot", "cdp_dom_summary":
		return s.callCDPTool(ctx, params.Name, params.Arguments)

	default:
		return errTool(fmt.Errorf("unknown tool: %s", params.Name))
	}
}

func (s *Server) callExec(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var args struct {
		Command    string   `json:"command"`
		Args       []string `json:"args"`
		Shell      bool     `json:"shell"`
		Dir        string   `json:"dir"`
		TimeoutMs  int      `json:"timeout_ms"`
		FullOutput bool     `json:"full_output"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errTool(err)
	}
	fullCmd := args.Command
	if len(args.Args) > 0 {
		fullCmd += " " + strings.Join(args.Args, " ")
	}
	if s.Policy != nil {
		if err := s.Policy.CheckExec(fullCmd, args.Dir); err != nil {
			s.pushTrayAudit("exec", fullCmd, false, err.Error())
			return errTool(err)
		}
	}
	cfg := s.policyConfig()
	res, err := runner.Run(ctx, runner.Request{
		Command:    args.Command,
		Args:       args.Args,
		Shell:      args.Shell,
		Dir:        args.Dir,
		Timeout:    time.Duration(args.TimeoutMs) * time.Millisecond,
		MaxBytes:   cfg.MaxOutputBytes,
		MaxLines:   cfg.MaxOutputLines,
		FullOutput: args.FullOutput,
	})
	if err != nil && !res.TimedOut {
		s.pushTrayAudit("exec", fullCmd, false, err.Error())
		return errTool(err)
	}
	s.pushTrayAudit("exec", fullCmd, true, "")
	return jsonTool(res)
}

func unmarshalOptionalArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (s *Server) callHyprQuery(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var args struct {
		Verbose bool `json:"verbose"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}

	endpoint := strings.TrimPrefix(name, "hypr_")
	if s.Policy != nil {
		if err := s.Policy.CheckHypr(endpoint, false); err != nil {
			s.pushTrayAudit("hypr", endpoint, false, err.Error())
			return errTool(err)
		}
	}
	c, err := hypr.NewClient()
	if err != nil {
		return errTool(err)
	}
	raw, err := c.QueryCompact(ctx, endpoint, args.Verbose)
	if err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		switch endpoint {
		case "clients":
			filtered, fErr := s.Policy.FilterClients(raw)
			if fErr != nil {
				s.pushTrayAudit("hypr", "clients", false, fErr.Error())
				return errTool(fErr)
			}
			raw = filtered
		case "activewindow":
			var win struct {
				Class string `json:"class"`
				Title string `json:"title"`
			}
			if json.Unmarshal(raw, &win) == nil && s.Policy.IsWindowDenied(win.Class, win.Title) {
				s.pushTrayAudit("hypr", "activewindow", false, "active window denied by policy")
				return errTool(fmt.Errorf("policy denied (hypr): active window %q is restricted", win.Class))
			}
		}
	}
	s.pushTrayAudit("hypr", endpoint, true, "")
	return okTool(string(raw))
}

func (s *Server) callHyprDispatch(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var args struct {
		Dispatcher string   `json:"dispatcher"`
		Args       []string `json:"args"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		if err := s.Policy.CheckHypr("dispatch "+args.Dispatcher, true); err != nil {
			s.pushTrayAudit("hypr", "dispatch "+args.Dispatcher, false, err.Error())
			return errTool(err)
		}
	}
	c, err := hypr.NewClient()
	if err != nil {
		return errTool(err)
	}
	if err := c.Dispatch(ctx, args.Dispatcher, args.Args...); err != nil {
		return errTool(err)
	}
	s.pushTrayAudit("hypr", "dispatch "+args.Dispatcher, true, "")
	return okTool("ok")
}

func (s *Server) callInputTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var req tray.InputRequest
	if err := unmarshalOptionalArgs(rawArgs, &req); err != nil {
		return errTool(err)
	}
	switch name {
	case "input_type":
		req.Kind = "type"
	case "input_key":
		req.Kind = "key"
	case "input_move":
		req.Kind = "move"
	case "input_click":
		req.Kind = "click"
	case "input_click_at":
		req.Kind = "click-at"
	case "input_scroll":
		req.Kind = "scroll"
	case "input_sequence":
		req.Kind = "sequence"
	default:
		return errTool(fmt.Errorf("unknown input tool: %s", name))
	}

	if s.Policy != nil {
		if err := s.Policy.CheckUinput(name); err != nil {
			s.pushTrayAudit("uinput", name, false, err.Error())
			return errTool(err)
		}
		if err := s.checkActiveWindowAllowed(ctx); err != nil {
			s.pushTrayAudit("uinput", name, false, err.Error())
			return errTool(err)
		}
	}

	if !req.DryRun && s.TraySocket != "" {
		if handled, err := tray.ForwardInput(ctx, s.TraySocket, req); handled {
			if err != nil {
				return errTool(err)
			}
			return okTool("ok")
		}
	}

	cfg := s.policyConfig()
	inputSpeed := cfg.InputSpeed
	if inputSpeed <= 0 {
		inputSpeed = 1.0
	}

	var dev *uinput.Device
	if req.DryRun {
		var err error
		dev, err = uinput.OpenVirtualDevice("tether-mcp", true)
		if err != nil {
			return errTool(err)
		}
		dev.Speed = inputSpeed
		defer dev.Close()
	} else {
		lane := tray.InputLane(req.Kind)
		if !cfg.AllowConcurrent {
			lane = "both"
		}
		var devPtr **uinput.Device
		var devName string
		switch lane {
		case "kbd":
			s.kbdMu.Lock()
			defer s.kbdMu.Unlock()
			devPtr = &s.kbdDev
			devName = "tether-mcp-kbd"
		case "ptr":
			s.ptrMu.Lock()
			defer s.ptrMu.Unlock()
			devPtr = &s.ptrDev
			devName = "tether-mcp-ptr"
		default:
			s.kbdMu.Lock()
			s.ptrMu.Lock()
			defer s.ptrMu.Unlock()
			defer s.kbdMu.Unlock()
			devPtr = &s.ptrDev
			devName = "tether-mcp-ptr"
		}

		if *devPtr == nil {
			d, err := uinput.OpenVirtualDevice(devName, false)
			if err != nil {
				return errTool(err)
			}
			*devPtr = d
		}
		dev = *devPtr
		dev.Speed = inputSpeed
		if s.Policy != nil {
			toolName := name
			dev.AbortCheck = func() error {
				return s.Policy.CheckUinput(toolName)
			}
		} else {
			dev.AbortCheck = nil
		}
		if hc, err := hypr.NewClient(); err == nil {
			if req.ExpectWindow != "" {
				if err := hc.CheckActiveWindowMatches(ctx, req.ExpectWindow); err != nil {
					return errTool(err)
				}
			}
			if lane != "kbd" {
				if cx, cy, err := hc.CursorPos(ctx); err == nil {
					dev.SetCursorPos(cx, cy)
				}
			}
		} else if req.ExpectWindow != "" {
			return errTool(err)
		}
	}

	if err := tray.ResolveInputOffsets(ctx, &req); err != nil {
		return errTool(err)
	}
	if err := tray.ExecuteInput(dev, req); err != nil {
		return errTool(err)
	}
	s.pushTrayAudit("uinput", name, true, "")
	if req.DryRun {
		return jsonTool(map[string]any{"dry_run": true, "events": len(dev.Events)})
	}
	return okTool("ok")
}

func (s *Server) callCDPTargets(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var args struct {
		BaseURL string `json:"base_url"`
		Verbose bool   `json:"verbose"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		if err := s.Policy.CheckCDP("targets", "", false); err != nil {
			s.pushTrayAudit("cdp", "targets", false, err.Error())
			return errTool(err)
		}
	}
	base := args.BaseURL
	if base == "" {
		base = s.CDPBaseURL
	}
	targets, err := cdp.ListTargetsFiltered(ctx, base, args.Verbose)
	if err != nil {
		return errTool(err)
	}
	s.pushTrayAudit("cdp", "targets", true, "")
	return jsonTool(targets)
}

func (s *Server) callCDPTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var args struct {
		WSURL      string            `json:"ws_url"`
		TargetID   string            `json:"target_id"`
		BaseURL    string            `json:"base_url"`
		URL        string            `json:"url"`
		Expression string            `json:"expression"`
		Format     string            `json:"format"`
		Quality    int               `json:"quality"`
		Scale      float64           `json:"scale"`
		Clip       *cdp.ViewportClip `json:"clip"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}

	isMutation := name == "cdp_navigate" || name == "cdp_eval"
	if s.Policy != nil {
		if err := s.Policy.CheckCDP(name, args.URL, isMutation); err != nil {
			s.pushTrayAudit("cdp", name, false, err.Error())
			return errTool(err)
		}
		if err := s.checkActiveWindowAllowed(ctx); err != nil {
			s.pushTrayAudit("cdp", name, false, err.Error())
			return errTool(err)
		}
	}

	base := args.BaseURL
	if base == "" {
		base = s.CDPBaseURL
	}
	wsURL, err := s.resolveAndCheckCDPTarget(ctx, name, base, args.WSURL, args.TargetID, isMutation)
	if err != nil {
		return errTool(err)
	}
	args.WSURL = wsURL

	conn, err := cdp.Connect(ctx, args.WSURL)
	if err != nil {
		return errTool(err)
	}
	defer conn.Close()

	switch name {
	case "cdp_navigate":
		res, err := conn.Navigate(ctx, args.URL)
		if err != nil {
			return errTool(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_eval":
		res, err := conn.Evaluate(ctx, args.Expression)
		if err != nil {
			return errTool(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_dom_summary":
		res, err := conn.DOMSummary(ctx)
		if err != nil {
			return errTool(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_screenshot":
		b64, err := conn.CaptureScreenshot(ctx, &cdp.ScreenshotOptions{
			Format:  args.Format,
			Quality: args.Quality,
			Scale:   args.Scale,
			Clip:    args.Clip,
		})
		if err != nil {
			return errTool(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		mime := "image/jpeg"
		if args.Format == "png" || args.Format == "webp" {
			mime = "image/" + args.Format
		}
		return imageTool("", b64, mime)
	default:
		return errTool(fmt.Errorf("unknown cdp tool: %s", name))
	}
}

func (s *Server) resolveAndCheckCDPTarget(ctx context.Context, name, base, wsURL, targetID string, isMutation bool) (string, error) {
	if wsURL == "" {
		target, err := cdp.ResolveTarget(ctx, base, targetID)
		if err != nil {
			return "", err
		}
		if s.Policy != nil {
			if err := s.Policy.CheckCDP(name, target.URL, isMutation); err != nil {
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
			if target.URL == "" && len(s.Policy.Config().CDPAllowDomains) > 0 {
				err := fmt.Errorf("policy denied (cdp): target URL is empty while cdp_allow_domains is active")
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
		}
		if target.WebSocketDebuggerURL == "" {
			return "", fmt.Errorf("cdp: target %q has no websocket debugger url", target.ID)
		}
		return target.WebSocketDebuggerURL, nil
	}

	if s.Policy != nil {
		cfg := s.Policy.Config()
		if len(cfg.CDPDenyPatterns) > 0 || len(cfg.CDPAllowDomains) > 0 {
			targets, err := cdp.ListTargets(ctx, base)
			if err != nil {
				err = fmt.Errorf("policy denied (cdp): cannot verify ws_url target while CDP URL rules are active: %w", err)
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
			var matched *cdp.Target
			for i := range targets {
				if targets[i].WebSocketDebuggerURL == wsURL {
					matched = &targets[i]
					break
				}
			}
			if matched == nil {
				err := fmt.Errorf("policy denied (cdp): ws_url does not match any known target while CDP URL rules are active")
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
			if err := s.Policy.CheckCDP(name, matched.URL, isMutation); err != nil {
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
			if matched.URL == "" && len(cfg.CDPAllowDomains) > 0 {
				err := fmt.Errorf("policy denied (cdp): target URL is empty while cdp_allow_domains is active")
				s.pushTrayAudit("cdp", name, false, err.Error())
				return "", err
			}
		}
	}
	return wsURL, nil
}

func (s *Server) activeWindowMeta(ctx context.Context) (string, string) {
	c, err := hypr.NewClient()
	if err != nil {
		return "", ""
	}
	raw, err := c.ActiveWindow(ctx)
	if err != nil {
		return "", ""
	}
	var win struct {
		Class string `json:"class"`
		Title string `json:"title"`
	}
	_ = json.Unmarshal(raw, &win)
	return win.Class, win.Title
}

func (s *Server) checkActiveWindowAllowed(ctx context.Context) error {
	if s.Policy == nil {
		return nil
	}
	class, title := s.activeWindowMeta(ctx)
	if class == "" && title == "" {
		return nil
	}
	if s.Policy.IsWindowDenied(class, title) {
		return fmt.Errorf("policy denied: active window %q (%q) is restricted", class, title)
	}
	return nil
}

func (s *Server) callA11yTree(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var args struct {
		App      string `json:"app"`
		Role     string `json:"role"`
		Text     string `json:"text"`
		MaxDepth int    `json:"max_depth"`
		MaxItems int    `json:"max_items"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		class, title := s.activeWindowMeta(ctx)
		if err := s.Policy.CheckScreen(class, title); err != nil {
			s.pushTrayAudit("screen", "a11y_tree", false, err.Error())
			return errTool(err)
		}
		if args.App != "" && s.Policy.IsWindowDenied(args.App, "") {
			err := fmt.Errorf("policy denied (screen): app %q is restricted", args.App)
			s.pushTrayAudit("screen", "a11y_tree", false, err.Error())
			return errTool(err)
		}
	}
	nodes, err := a11y.QueryTree(ctx, a11y.Options{
		App:      args.App,
		Role:     args.Role,
		Text:     args.Text,
		MaxDepth: args.MaxDepth,
		MaxItems: args.MaxItems,
	})
	if err != nil {
		s.pushTrayAudit("screen", "a11y_tree", false, err.Error())
		return errTool(err)
	}
	if s.Policy != nil {
		nodes = filterDeniedA11yNodes(s.Policy, nodes)
	}
	s.pushTrayAudit("screen", "a11y_tree", true, "")
	return jsonTool(nodes)
}

func filterDeniedA11yNodes(pm *policy.Manager, nodes []a11y.Node) []a11y.Node {
	filtered := make([]a11y.Node, 0, len(nodes))
	for _, n := range nodes {
		if pm.IsWindowDenied(n.App, n.Name) {
			continue
		}
		filtered = append(filtered, n)
	}
	return filtered
}

func (s *Server) callScreenCapture(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var opts screen.Options
	if err := unmarshalOptionalArgs(rawArgs, &opts); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		class, title := s.activeWindowMeta(ctx)
		if err := s.Policy.CheckScreen(class, title); err != nil {
			s.pushTrayAudit("screen", "capture", false, err.Error())
			return errTool(err)
		}
	}
	res, err := screen.Capture(ctx, opts)
	if err != nil {
		s.pushTrayAudit("screen", "capture", false, err.Error())
		return errTool(err)
	}
	s.pushTrayAudit("screen", "capture", true, "")
	meta, _ := json.Marshal(map[string]any{
		"format":      res.Format,
		"width":       res.Width,
		"height":      res.Height,
		"bytes":       res.Bytes,
		"output_path": opts.OutputPath,
	})
	b64 := res.Base64
	if b64 == "" && len(res.Data) > 0 {
		b64 = base64.StdEncoding.EncodeToString(res.Data)
	}
	return imageTool(string(meta), b64, "image/"+res.Format)
}

func (s *Server) callClipboard(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	class, title := s.activeWindowMeta(ctx)
	if name == "clipboard_get" {
		var empty struct{}
		if err := unmarshalOptionalArgs(rawArgs, &empty); err != nil {
			return errTool(err)
		}
		if s.Policy != nil {
			if err := s.Policy.CheckClipboard("get", false, class, title); err != nil {
				s.pushTrayAudit("clipboard", "get", false, err.Error())
				return errTool(err)
			}
		}
		cfg := s.policyConfig()
		res, err := runner.Run(ctx, runner.Request{
			Command:  "wl-paste",
			Args:     []string{"--no-newline"},
			MaxBytes: cfg.MaxOutputBytes,
			MaxLines: cfg.MaxOutputLines,
		})
		if err != nil {
			return errTool(err)
		}
		if res.ExitCode != 0 {
			return errTool(fmt.Errorf("wl-paste exit %d: %s", res.ExitCode, res.Stderr))
		}
		s.pushTrayAudit("clipboard", "get", true, "")
		return okTool(res.Stdout)
	}

	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		if err := s.Policy.CheckClipboard("set", true, class, title); err != nil {
			s.pushTrayAudit("clipboard", "set", false, err.Error())
			return errTool(err)
		}
	}
	cmd := exec.CommandContext(ctx, "wl-copy")
	cmd.Stdin = strings.NewReader(args.Text)
	if out, err := cmd.CombinedOutput(); err != nil {
		return errTool(fmt.Errorf("wl-copy failed: %w (%s)", err, strings.TrimSpace(string(out))))
	}
	s.pushTrayAudit("clipboard", "set", true, "")
	return okTool("ok")
}

func (s *Server) policyConfig() policy.Config {
	if s.Policy != nil {
		return s.Policy.Config()
	}
	return policy.DefaultConfig()
}

// pushTrayAudit best-effort notifies the tray daemon over $XDG_RUNTIME_DIR/tether.sock.
func (s *Server) pushTrayAudit(tool, action string, allowed bool, reason string) {
	if s.TraySocket == "" {
		return
	}
	conn, err := net.DialTimeout("unix", s.TraySocket, 100*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(100 * time.Millisecond))
	_ = json.NewEncoder(conn).Encode(map[string]any{
		"op":      "record_audit",
		"tool":    tool,
		"action":  action,
		"allowed": allowed,
		"reason":  reason,
	})
}

func okTool(text string) toolResult {
	return toolResult{Content: []contentItem{{Type: "text", Text: text}}}
}

func imageTool(metaText, data, mime string) toolResult {
	var items []contentItem
	if metaText != "" {
		items = append(items, contentItem{Type: "text", Text: metaText})
	}
	if data != "" {
		items = append(items, contentItem{Type: "image", Data: data, MimeType: mime})
	}
	return toolResult{Content: items}
}

func errTool(err error) toolResult {
	return toolResult{
		Content: []contentItem{{Type: "text", Text: err.Error()}},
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
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp() map[string]any  { return map[string]any{"type": "string"} }
func boolProp() map[string]any { return map[string]any{"type": "boolean"} }
func intProp() map[string]any  { return map[string]any{"type": "integer"} }
func numProp() map[string]any  { return map[string]any{"type": "number"} }

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "exec",
			Description: "Run command or shell script",
			InputSchema: schema(map[string]any{
				"command":     strProp(),
				"args":        map[string]any{"type": "array", "items": strProp()},
				"shell":       boolProp(),
				"dir":         strProp(),
				"timeout_ms":  intProp(),
				"full_output": boolProp(),
			}, "command"),
		},
		{Name: "hypr_workspaces", Description: "List workspaces", InputSchema: schema(map[string]any{"verbose": boolProp()})},
		{Name: "hypr_clients", Description: "List windows", InputSchema: schema(map[string]any{"verbose": boolProp()})},
		{Name: "hypr_activewindow", Description: "Get active window", InputSchema: schema(map[string]any{})},
		{Name: "hypr_monitors", Description: "List monitors", InputSchema: schema(map[string]any{"verbose": boolProp()})},
		{
			Name:        "hypr_dispatch",
			Description: "Run Hyprland dispatcher (Lua or legacy)",
			InputSchema: schema(map[string]any{
				"dispatcher": strProp(),
				"args":       map[string]any{"type": "array", "items": strProp()},
			}, "dispatcher"),
		},
		{Name: "input_type", Description: "Type text", InputSchema: schema(map[string]any{"text": strProp(), "delay_ms": intProp(), "expect_window": strProp(), "dry_run": boolProp()}, "text")},
		{Name: "input_key", Description: "Send key combo", InputSchema: schema(map[string]any{"combo": strProp(), "expect_window": strProp(), "dry_run": boolProp()}, "combo")},
		{Name: "input_move", Description: "Move mouse", InputSchema: schema(map[string]any{"dx": intProp(), "dy": intProp(), "speed": numProp(), "expect_window": strProp(), "dry_run": boolProp()}, "dx", "dy")},
		{Name: "input_click", Description: "Click mouse", InputSchema: schema(map[string]any{"button": strProp(), "expect_window": strProp(), "dry_run": boolProp()})},
		{
			Name:        "input_click_at",
			Description: "Move mouse to pixel (x,y) on (screen_w x screen_h) and click (auto-resolves bounds; set active_window=true for window-relative)",
			InputSchema: schema(map[string]any{
				"x": intProp(), "y": intProp(), "screen_w": intProp(), "screen_h": intProp(),
				"active_window": boolProp(), "expect_window": strProp(), "speed": numProp(),
				"button": strProp(), "dry_run": boolProp(),
			}, "x", "y"),
		},
		{Name: "input_scroll", Description: "Scroll wheel", InputSchema: schema(map[string]any{"delta": intProp(), "expect_window": strProp(), "dry_run": boolProp()}, "delta")},
		{
			Name:        "input_sequence",
			Description: "Run batched input steps",
			InputSchema: schema(map[string]any{
				"steps":         map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"active_window": boolProp(),
				"expect_window": strProp(),
				"speed":         numProp(),
				"dry_run":       boolProp(),
			}, "steps"),
		},
		{
			Name:        "a11y_tree",
			Description: "Query AT-SPI2 accessibility tree for visible UI elements and screen coordinates",
			InputSchema: schema(map[string]any{
				"app":       strProp(),
				"role":      strProp(),
				"text":      strProp(),
				"max_depth": intProp(),
				"max_items": intProp(),
			}),
		},
		{
			Name:        "screen_capture",
			Description: "Capture screen/region/active window via grim (JPEG q60 default)",
			InputSchema: schema(map[string]any{
				"active_window":     boolProp(),
				"region":            strProp(),
				"format":            strProp(),
				"quality":           intProp(),
				"scale":             numProp(),
				"output_path":       strProp(),
				"wait_change":       boolProp(),
				"change_timeout_ms": intProp(),
			}),
		},
		{Name: "clipboard_get", Description: "Read Wayland clipboard via wl-paste", InputSchema: schema(map[string]any{})},
		{Name: "clipboard_set", Description: "Write Wayland clipboard via wl-copy", InputSchema: schema(map[string]any{"text": strProp()}, "text")},
		{Name: "cdp_targets", Description: "List Chrome CDP targets", InputSchema: schema(map[string]any{"base_url": strProp(), "verbose": boolProp()})},
		{Name: "cdp_navigate", Description: "Navigate CDP target", InputSchema: schema(map[string]any{"ws_url": strProp(), "target_id": strProp(), "base_url": strProp(), "url": strProp()}, "url")},
		{Name: "cdp_eval", Description: "Eval JS in CDP target", InputSchema: schema(map[string]any{"ws_url": strProp(), "target_id": strProp(), "base_url": strProp(), "expression": strProp()}, "expression")},
		{Name: "cdp_dom_summary", Description: "Summarize visible DOM controls", InputSchema: schema(map[string]any{"ws_url": strProp(), "target_id": strProp(), "base_url": strProp()})},
		{
			Name:        "cdp_screenshot",
			Description: "Capture JPEG/PNG screenshot",
			InputSchema: schema(map[string]any{
				"ws_url":    strProp(),
				"target_id": strProp(),
				"base_url":  strProp(),
				"format":    strProp(),
				"quality":   intProp(),
				"scale":     numProp(),
				"clip":      map[string]any{"type": "object"},
			}),
		},
	}
}
