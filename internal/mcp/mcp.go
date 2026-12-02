package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"tether/internal/a11y"
	"tether/internal/cdp"
	"tether/internal/hypr"
	"tether/internal/overlay"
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

	cdpPool *cdp.Pool

	refsMu   sync.Mutex
	a11yRefs map[string]a11y.Node

	lastScreenMu sync.Mutex
	lastScreen   *screen.Result

	cursorOv  *overlay.Cursor
	cursorTry bool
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

func (s *Server) closeAll() {
	s.closeUinput()
	if s.cursorOv != nil {
		_ = s.cursorOv.Close()
		s.cursorOv = nil
	}
	if s.cdpPool != nil {
		_ = s.cdpPool.CloseAll()
	}
}

// Close releases all pooled CDP connections, uinput devices, and overlays.
func (s *Server) Close() {
	s.closeAll()
}

// OpenAITools returns the server's tool definitions formatted for OpenAI-compatible chat/completions APIs.
func (s *Server) OpenAITools() []map[string]any {
	defs := toolDefinitions()
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        d.Name,
				"description": d.Description,
				"parameters":  d.InputSchema,
			},
		})
	}
	return out
}

// CallToolDirect invokes a tether tool in-process with full policy enforcement.
func (s *Server) CallToolDirect(ctx context.Context, name string, args json.RawMessage) (text, imageB64, mime string, isErr bool) {
	res := s.callTool(ctx, toolCallParams{Name: name, Arguments: args})
	var texts []string
	for _, c := range res.Content {
		switch c.Type {
		case "text":
			texts = append(texts, c.Text)
		case "image":
			imageB64 = c.Data
			mime = c.MimeType
		}
	}
	return strings.Join(texts, "\n"), imageB64, mime, res.IsError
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
	sock := tray.DefaultSocketPath()
	if envSock, ok := os.LookupEnv("TETHER_SOCKET"); ok {
		sock = envSock
	}
	return &Server{
		Policy:     pm,
		CDPBaseURL: "http://127.0.0.1:9222",
		TraySocket: sock,
		cdpPool:    cdp.NewPool(),
		a11yRefs:   make(map[string]a11y.Node),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	defer s.closeAll()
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

	case "input_type", "input_key", "input_move", "input_click", "input_double_click", "input_click_at", "input_drag", "input_scroll", "input_sequence":
		return s.callInputTool(ctx, params.Name, params.Arguments)

	case "screen_capture":
		return s.callScreenCapture(ctx, params.Arguments)

	case "a11y_tree":
		return s.callA11yTree(ctx, params.Arguments)

	case "a11y_act":
		return s.callA11yAct(ctx, params.Arguments)

	case "clipboard_get", "clipboard_set":
		return s.callClipboard(ctx, params.Name, params.Arguments)

	case "cdp_targets":
		return s.callCDPTargets(ctx, params.Arguments)

	case "cdp_launch":
		return s.callCDPLaunch(ctx, params.Arguments)

	case "cdp_navigate", "cdp_eval", "cdp_screenshot", "cdp_dom_summary", "cdp_click", "cdp_type", "cdp_press_key", "cdp_scroll", "cdp_wait", "cdp_sequence":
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
	if strings.TrimSpace(args.Command) == "" {
		return errTool(fmt.Errorf("exec: command is required"))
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
	if strings.TrimSpace(args.Dispatcher) == "" {
		return errTool(fmt.Errorf("hypr_dispatch: dispatcher is required"))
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

type captureAfterOpts struct {
	CaptureAfter        bool    `json:"capture_after"`
	WaitChange          bool    `json:"wait_change"`
	ChangeTimeoutMs     int     `json:"change_timeout_ms"`
	SettleMs            int     `json:"settle_ms"`
	CaptureScale        float64 `json:"capture_scale"`
	CaptureActiveWindow *bool   `json:"capture_active_window"`
}

func (s *Server) finishInputResult(ctx context.Context, req tray.InputRequest, dryRun bool, events int, capOpts captureAfterOpts) toolResult {
	if dryRun {
		return jsonTool(map[string]any{"dry_run": true, "events": events})
	}
	if !capOpts.CaptureAfter {
		return okTool("ok")
	}
	if s.Policy != nil {
		class, title := s.activeWindowMeta(ctx)
		if err := s.Policy.CheckScreen(class, title); err != nil {
			return errTool(err)
		}
	}
	settle := capOpts.SettleMs
	if settle <= 0 && !capOpts.WaitChange {
		settle = 80
	}
	if settle > 0 {
		select {
		case <-ctx.Done():
			return errTool(ctx.Err())
		case <-time.After(time.Duration(settle) * time.Millisecond):
		}
	}
	scale := capOpts.CaptureScale
	if scale <= 0 {
		scale = 0.5
	}
	activeWin := req.ActiveWindow
	if capOpts.CaptureActiveWindow != nil {
		activeWin = *capOpts.CaptureActiveWindow
	}
	res, err := screen.Capture(ctx, screen.Options{
		ActiveWindow:    activeWin,
		Format:          "jpeg",
		Quality:         60,
		Scale:           scale,
		WaitChange:      capOpts.WaitChange,
		ChangeTimeoutMs: capOpts.ChangeTimeoutMs,
	})
	if err != nil {
		return errTool(err)
	}
	s.setLastScreen(res)
	metaMap := map[string]any{
		"status":   "ok",
		"format":   res.Format,
		"width":    res.Width,
		"height":   res.Height,
		"origin_x": res.OriginX,
		"origin_y": res.OriginY,
		"bytes":    res.Bytes,
		"scale":    res.Scale,
	}
	if res.LogicalWidth > 0 {
		metaMap["logical_width"] = res.LogicalWidth
	}
	if res.LogicalHeight > 0 {
		metaMap["logical_height"] = res.LogicalHeight
	}
	meta, _ := json.Marshal(metaMap)
	b64 := res.Base64
	if b64 == "" && len(res.Data) > 0 {
		b64 = base64.StdEncoding.EncodeToString(res.Data)
	}
	return imageTool(string(meta), b64, "image/"+res.Format)
}

func (s *Server) callInputTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var wrapper struct {
		tray.InputRequest
		Ref        string `json:"ref"`
		CoordSpace string `json:"coord_space"`
		captureAfterOpts
	}
	if err := unmarshalOptionalArgs(rawArgs, &wrapper); err != nil {
		return errTool(err)
	}
	req := wrapper.InputRequest
	switch name {
	case "input_type":
		req.Kind = "type"
	case "input_key":
		req.Kind = "key"
	case "input_move":
		req.Kind = "move"
	case "input_click":
		req.Kind = "click"
	case "input_double_click":
		req.Kind = "double-click"
	case "input_click_at":
		req.Kind = "click-at"
	case "input_drag":
		req.Kind = "drag"
	case "input_scroll":
		req.Kind = "scroll"
	case "input_sequence":
		req.Kind = "sequence"
	default:
		return errTool(fmt.Errorf("unknown input tool: %s", name))
	}

	if wrapper.Ref != "" {
		node, ok := s.getA11yRef(wrapper.Ref)
		if !ok {
			return errTool(fmt.Errorf("unknown a11y ref %q (call a11y_tree first)", wrapper.Ref))
		}
		req.X = node.CX
		req.Y = node.CY
		req.ActiveWindow = false
	} else if wrapper.CoordSpace != "" {
		switch strings.ToLower(strings.TrimSpace(wrapper.CoordSpace)) {
		case "global":
			req.ActiveWindow = false
		case "window":
			req.ActiveWindow = true
		case "screen_capture":
			ls := s.getLastScreen()
			if ls == nil {
				return errTool(fmt.Errorf("coord_space=screen_capture requires a prior screen_capture call"))
			}
			req.X = scaleScreenCoord(req.X, ls.Width, ls.LogicalWidth, ls.OriginX)
			req.Y = scaleScreenCoord(req.Y, ls.Height, ls.LogicalHeight, ls.OriginY)
			if req.Kind == "drag" {
				req.X2 = scaleScreenCoord(req.X2, ls.Width, ls.LogicalWidth, ls.OriginX)
				req.Y2 = scaleScreenCoord(req.Y2, ls.Height, ls.LogicalHeight, ls.OriginY)
			}
			req.ActiveWindow = false
		default:
			return errTool(fmt.Errorf("invalid coord_space %q (expected global, window, or screen_capture)", wrapper.CoordSpace))
		}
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
			return s.finishInputResult(ctx, req, false, 0, wrapper.captureAfterOpts)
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
				if !s.cursorTry {
					s.cursorTry = true
					if ov, oerr := overlay.Connect(); oerr == nil {
						s.cursorOv = ov
					}
				}
				var minX, minY int32
				if gx, gy, _, _, gerr := hc.DesktopGeometry(ctx); gerr == nil {
					minX, minY = gx, gy
				}
				monX, monY := tray.FocusedMonitorOrigin(ctx, hc)
				if cx, cy, err := hc.CursorPos(ctx); err == nil {
					dev.SetCursorPos(cx-minX, cy-minY)
				}
				tray.AttachCursorOverlay(dev, s.cursorOv, minX, minY, monX, monY)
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
	return s.finishInputResult(ctx, req, req.DryRun, len(dev.Events), wrapper.captureAfterOpts)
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

func (s *Server) callCDPLaunch(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var opts cdp.LaunchOptions
	if err := unmarshalOptionalArgs(rawArgs, &opts); err != nil {
		return errTool(err)
	}
	if s.Policy != nil {
		if err := s.Policy.CheckCDP("cdp_launch", opts.URL, true); err != nil {
			s.pushTrayAudit("cdp", "launch", false, err.Error())
			return errTool(err)
		}
		if opts.Binary != "" {
			if err := s.Policy.CheckExec(opts.Binary, ""); err != nil {
				s.pushTrayAudit("cdp", "launch", false, err.Error())
				return errTool(err)
			}
		}
		if opts.UserDataDir != "" {
			if err := s.Policy.CheckExec("", opts.UserDataDir); err != nil {
				s.pushTrayAudit("cdp", "launch", false, err.Error())
				return errTool(err)
			}
		}
	}
	res, err := cdp.LaunchBrowser(ctx, opts)
	if err != nil {
		s.pushTrayAudit("cdp", "launch", false, err.Error())
		return errTool(err)
	}
	s.pushTrayAudit("cdp", "launch", true, "")
	return jsonTool(res)
}

func (s *Server) callCDPTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	var args struct {
		WSURL      string            `json:"ws_url"`
		TargetID   string            `json:"target_id"`
		BaseURL    string            `json:"base_url"`
		URL        string            `json:"url"`
		WaitUntil  string            `json:"wait_until"`
		Expression string            `json:"expression"`
		Selector   string            `json:"selector"`
		Text       string            `json:"text"`
		Submit     bool              `json:"submit"`
		Key        string            `json:"key"`
		DeltaX     float64           `json:"delta_x"`
		DeltaY     float64           `json:"delta_y"`
		TimeoutMs  int               `json:"timeout_ms"`
		Steps      []cdp.SequenceStep `json:"steps"`
		X          *float64          `json:"x"`
		Y          *float64          `json:"y"`
		Button     string            `json:"button"`
		Format     string            `json:"format"`
		Quality    int               `json:"quality"`
		Scale      float64           `json:"scale"`
		Clip       *cdp.ViewportClip `json:"clip"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}
	switch name {
	case "cdp_navigate":
		if strings.TrimSpace(args.URL) == "" {
			return errTool(fmt.Errorf("cdp_navigate: url is required"))
		}
	case "cdp_eval":
		if strings.TrimSpace(args.Expression) == "" {
			return errTool(fmt.Errorf("cdp_eval: expression is required"))
		}
	case "cdp_click":
		if args.Selector == "" && (args.X == nil || args.Y == nil) {
			return errTool(fmt.Errorf("cdp_click requires selector or both x and y"))
		}
	case "cdp_type":
		if args.Text == "" {
			return errTool(fmt.Errorf("cdp_type: text is required"))
		}
	case "cdp_press_key":
		if strings.TrimSpace(args.Key) == "" {
			return errTool(fmt.Errorf("cdp_press_key: key is required"))
		}
	case "cdp_wait":
		if strings.TrimSpace(args.Selector) == "" && strings.TrimSpace(args.Expression) == "" {
			return errTool(fmt.Errorf("cdp_wait requires selector or expression"))
		}
	case "cdp_sequence":
		if len(args.Steps) == 0 {
			return errTool(fmt.Errorf("cdp_sequence: steps is required"))
		}
	}

	isMutation := name == "cdp_navigate" || name == "cdp_eval" || name == "cdp_click" ||
		name == "cdp_type" || name == "cdp_press_key" || name == "cdp_scroll" || name == "cdp_sequence"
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

	conn, pooled, err := s.getCDPConn(ctx, args.WSURL)
	if err != nil {
		return errTool(err)
	}
	if !pooled {
		defer conn.Close()
	}

	invalidateOnErr := func(err error) toolResult {
		if pooled && s.cdpPool != nil {
			s.cdpPool.Invalidate(args.WSURL)
		}
		return errTool(err)
	}

	switch name {
	case "cdp_navigate":
		var res json.RawMessage
		var err error
		if strings.TrimSpace(args.WaitUntil) != "" {
			res, err = conn.NavigateWait(ctx, args.URL, args.WaitUntil)
		} else {
			res, err = conn.Navigate(ctx, args.URL)
		}
		if err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_eval":
		res, err := conn.Evaluate(ctx, args.Expression)
		if err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_dom_summary":
		res, err := conn.DOMSummary(ctx)
		if err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool(string(res))
	case "cdp_click":
		if args.Selector != "" {
			if err := conn.ClickSelector(ctx, args.Selector); err != nil {
				return invalidateOnErr(err)
			}
			s.pushTrayAudit("cdp", name, true, "")
			return okTool("ok")
		}
		if args.X == nil || args.Y == nil {
			return errTool(fmt.Errorf("cdp_click requires selector or both x and y"))
		}
		if args.Button != "" && args.Button != "left" {
			if err := conn.DispatchMouse(ctx, "mouseMoved", *args.X, *args.Y, "none"); err != nil {
				return invalidateOnErr(err)
			}
			if err := conn.DispatchMouse(ctx, "mousePressed", *args.X, *args.Y, args.Button); err != nil {
				return invalidateOnErr(err)
			}
			if err := conn.DispatchMouse(ctx, "mouseReleased", *args.X, *args.Y, args.Button); err != nil {
				return invalidateOnErr(err)
			}
		} else {
			if err := conn.ClickAt(ctx, *args.X, *args.Y); err != nil {
				return invalidateOnErr(err)
			}
			_ = conn.ShowPageCursor(ctx, *args.X, *args.Y, true)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_type":
		if args.Selector != "" {
			if err := conn.FillSelector(ctx, args.Selector, args.Text); err != nil {
				return invalidateOnErr(err)
			}
		} else {
			if err := conn.TypeText(ctx, args.Text); err != nil {
				return invalidateOnErr(err)
			}
		}
		if args.Submit {
			if err := conn.PressKey(ctx, "Enter"); err != nil {
				return invalidateOnErr(err)
			}
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_press_key":
		if err := conn.PressKey(ctx, args.Key); err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_scroll":
		if err := conn.Scroll(ctx, args.DeltaX, args.DeltaY); err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_wait":
		timeout := 5 * time.Second
		if args.TimeoutMs > 0 {
			timeout = time.Duration(args.TimeoutMs) * time.Millisecond
		}
		var err error
		if strings.TrimSpace(args.Selector) != "" {
			err = conn.WaitForSelector(ctx, args.Selector, timeout)
		} else {
			err = conn.WaitForFunction(ctx, args.Expression, timeout)
		}
		if err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_sequence":
		if s.Policy != nil {
			for _, st := range args.Steps {
				if strings.EqualFold(strings.TrimSpace(st.Action), "navigate") && st.URL != "" {
					if err := s.Policy.CheckCDP("cdp_navigate", st.URL, true); err != nil {
						s.pushTrayAudit("cdp", name, false, err.Error())
						return errTool(err)
					}
				}
			}
		}
		if err := conn.ExecuteSequence(ctx, args.Steps); err != nil {
			return invalidateOnErr(err)
		}
		s.pushTrayAudit("cdp", name, true, "")
		return okTool("ok")
	case "cdp_screenshot":
		b64, err := conn.CaptureScreenshot(ctx, &cdp.ScreenshotOptions{
			Format:  args.Format,
			Quality: args.Quality,
			Scale:   args.Scale,
			Clip:    args.Clip,
		})
		if err != nil {
			return invalidateOnErr(err)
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

func (s *Server) getCDPConn(ctx context.Context, wsURL string) (*cdp.Conn, bool, error) {
	if s.cdpPool != nil {
		conn, err := s.cdpPool.GetOrConnect(ctx, wsURL)
		return conn, true, err
	}
	conn, err := cdp.Connect(ctx, wsURL)
	return conn, false, err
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

type a11yNodeWithRef struct {
	Ref string `json:"ref,omitempty"`
	a11y.Node
}

func (s *Server) setA11yRefs(nodes []a11y.Node) []a11yNodeWithRef {
	out := make([]a11yNodeWithRef, len(nodes))
	refs := make(map[string]a11y.Node, len(nodes))
	for i, n := range nodes {
		ref := fmt.Sprintf("e%d", i+1)
		refs[ref] = n
		out[i] = a11yNodeWithRef{Ref: ref, Node: n}
	}
	s.refsMu.Lock()
	s.a11yRefs = refs
	s.refsMu.Unlock()
	return out
}

func (s *Server) getA11yRef(ref string) (a11y.Node, bool) {
	s.refsMu.Lock()
	defer s.refsMu.Unlock()
	if s.a11yRefs == nil {
		return a11y.Node{}, false
	}
	n, ok := s.a11yRefs[ref]
	return n, ok
}

func (s *Server) setLastScreen(res screen.Result) {
	s.lastScreenMu.Lock()
	cp := res
	cp.Data = nil
	cp.Base64 = ""
	s.lastScreen = &cp
	s.lastScreenMu.Unlock()
}

func (s *Server) getLastScreen() *screen.Result {
	s.lastScreenMu.Lock()
	defer s.lastScreenMu.Unlock()
	if s.lastScreen == nil {
		return nil
	}
	cp := *s.lastScreen
	return &cp
}

func scaleScreenCoord(v int32, imgDim, logicalDim, origin int) int32 {
	if imgDim > 0 && logicalDim > 0 && imgDim != logicalDim {
		return int32(math.Round(float64(v)*float64(logicalDim)/float64(imgDim))) + int32(origin)
	}
	return int32(v) + int32(origin)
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
	withRefs := s.setA11yRefs(nodes)
	s.pushTrayAudit("screen", "a11y_tree", true, "")
	return jsonTool(withRefs)
}

func (s *Server) callA11yAct(ctx context.Context, rawArgs json.RawMessage) toolResult {
	var args struct {
		Ref    string `json:"ref"`
		Dest   string `json:"dest"`
		Path   string `json:"path"`
		Action string `json:"action"`
	}
	if err := unmarshalOptionalArgs(rawArgs, &args); err != nil {
		return errTool(err)
	}
	if args.Ref != "" {
		n, ok := s.getA11yRef(args.Ref)
		if !ok {
			return errTool(fmt.Errorf("unknown a11y ref %q (call a11y_tree first)", args.Ref))
		}
		args.Dest = n.Dest
		args.Path = n.Path
	}
	if strings.TrimSpace(args.Dest) == "" || strings.TrimSpace(args.Path) == "" {
		return errTool(fmt.Errorf("a11y_act requires ref or both dest and path"))
	}
	if s.Policy != nil {
		if err := s.Policy.CheckUinput("a11y_act"); err != nil {
			s.pushTrayAudit("uinput", "a11y_act", false, err.Error())
			return errTool(err)
		}
		if err := s.checkActiveWindowAllowed(ctx); err != nil {
			s.pushTrayAudit("uinput", "a11y_act", false, err.Error())
			return errTool(err)
		}
	}
	act := strings.TrimSpace(args.Action)
	if act == "" {
		act = "click"
	}
	var err error
	if strings.EqualFold(act, "focus") {
		err = a11y.GrabFocus(ctx, args.Dest, args.Path)
	} else {
		err = a11y.DoAction(ctx, args.Dest, args.Path, act)
	}
	if err != nil {
		s.pushTrayAudit("uinput", "a11y_act", false, err.Error())
		return errTool(err)
	}
	s.pushTrayAudit("uinput", "a11y_act", true, "")
	return okTool("ok")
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
	s.setLastScreen(res)
	s.pushTrayAudit("screen", "capture", true, "")
	metaMap := map[string]any{
		"format":      res.Format,
		"width":       res.Width,
		"height":      res.Height,
		"origin_x":    res.OriginX,
		"origin_y":    res.OriginY,
		"bytes":       res.Bytes,
		"output_path": opts.OutputPath,
	}
	if res.LogicalWidth > 0 {
		metaMap["logical_width"] = res.LogicalWidth
	}
	if res.LogicalHeight > 0 {
		metaMap["logical_height"] = res.LogicalHeight
	}
	if res.Scale > 0 {
		metaMap["scale"] = res.Scale
	}
	meta, _ := json.Marshal(metaMap)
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
			s.pushTrayAudit("clipboard", "get", false, err.Error())
			return errTool(err)
		}
		if res.ExitCode != 0 {
			err := fmt.Errorf("wl-paste exit %d: %s", res.ExitCode, res.Stderr)
			s.pushTrayAudit("clipboard", "get", false, err.Error())
			return errTool(err)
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
	copyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(copyCtx, "wl-copy")
	cmd.Stdin = strings.NewReader(args.Text)
	if out, err := cmd.CombinedOutput(); err != nil {
		err = fmt.Errorf("wl-copy failed: %w (%s)", err, strings.TrimSpace(string(out)))
		s.pushTrayAudit("clipboard", "set", false, err.Error())
		return errTool(err)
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

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}
func strPropD(desc string) map[string]any  { return prop("string", desc) }
func boolPropD(desc string) map[string]any { return prop("boolean", desc) }
func intPropD(desc string) map[string]any  { return prop("integer", desc) }
func numPropD(desc string) map[string]any  { return prop("number", desc) }

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "exec",
			Description: "Run command or shell script",
			InputSchema: schema(map[string]any{
				"command":     strPropD("Executable name or shell command string (when shell=true)"),
				"args":        map[string]any{"type": "array", "items": strPropD("Command argument"), "description": "Arguments passed to command"},
				"shell":       boolPropD("Run command via sh -c"),
				"dir":         strPropD("Working directory"),
				"timeout_ms":  intPropD("Timeout in milliseconds"),
				"full_output": boolPropD("Disable head+tail output truncation"),
			}, "command"),
		},
		{Name: "hypr_workspaces", Description: "List workspaces", InputSchema: schema(map[string]any{"verbose": boolPropD("Return full Hyprland JSON fields")})},
		{Name: "hypr_clients", Description: "List windows", InputSchema: schema(map[string]any{"verbose": boolPropD("Return full Hyprland JSON fields")})},
		{Name: "hypr_activewindow", Description: "Get active window", InputSchema: schema(map[string]any{})},
		{Name: "hypr_monitors", Description: "List monitors", InputSchema: schema(map[string]any{"verbose": boolPropD("Return full Hyprland JSON fields")})},
		{
			Name:        "hypr_dispatch",
			Description: "Run Hyprland dispatcher (Lua or legacy)",
			InputSchema: schema(map[string]any{
				"dispatcher": strPropD("Dispatcher name or Hyprland Lua expression"),
				"args":       map[string]any{"type": "array", "items": strPropD("Dispatcher argument"), "description": "Optional dispatcher arguments"},
			}, "dispatcher"),
		},
		{
			Name:        "input_type",
			Description: "Type text via virtual keyboard",
			InputSchema: schema(map[string]any{
				"text":          strPropD("Text to type"),
				"delay_ms":      intPropD("Per-keystroke delay in ms"),
				"fast":          boolPropD("Use minimal typing delay"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}, "text"),
		},
		{
			Name:        "input_key",
			Description: "Send key combo via virtual keyboard",
			InputSchema: schema(map[string]any{
				"combo":         strPropD("Key combo (e.g. 'ctrl+c', 'Return', 'alt+Tab')"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}, "combo"),
		},
		{
			Name:        "input_move",
			Description: "Move mouse by relative delta",
			InputSchema: schema(map[string]any{
				"dx":            intPropD("Relative X delta in logical pixels"),
				"dy":            intPropD("Relative Y delta in logical pixels"),
				"speed":         numPropD("Pointer speed multiplier"),
				"fast":          boolPropD("Jump pointer directly without human-paced interpolation"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}, "dx", "dy"),
		},
		{
			Name:        "input_click",
			Description: "Click mouse button at current cursor position",
			InputSchema: schema(map[string]any{
				"button":        strPropD("Mouse button: left (default), right, middle"),
				"fast":          boolPropD("Minimal press/release delay"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}),
		},
		{
			Name:        "input_double_click",
			Description: "Double-click mouse button at current cursor position",
			InputSchema: schema(map[string]any{
				"button":        strPropD("Mouse button: left (default), right, middle"),
				"fast":          boolPropD("Minimal press/release delay"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}),
		},
		{
			Name:        "input_click_at",
			Description: "Move mouse to logical (x,y) or a11y ref and click. Supports coord_space ('global', 'window', 'screen_capture') or ref from a11y_tree.",
			InputSchema: schema(map[string]any{
				"x":             intPropD("Target X (global by default, or according to coord_space)"),
				"y":             intPropD("Target Y (global by default, or according to coord_space)"),
				"ref":           strPropD("Optional element ref from a11y_tree (e.g. 'e1'); overrides x/y"),
				"coord_space":   strPropD("Coordinate space: 'global' (default), 'window', or 'screen_capture' (auto-scales from last screen_capture)"),
				"screen_w":      intPropD("Optional logical desktop width (omit or 0 to auto-resolve from hypr_monitors)"),
				"screen_h":      intPropD("Optional logical desktop height (omit or 0 to auto-resolve from hypr_monitors)"),
				"active_window": boolPropD("Interpret (x, y) relative to active window origin; do NOT set true for global a11y_tree coords"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"speed":                 numPropD("Pointer speed multiplier"),
				"fast":                  boolPropD("Jump pointer directly without human-paced interpolation"),
				"button":                strPropD("Mouse button: left (default), right, middle"),
				"capture_after":         boolPropD("Wait to settle and return a post-action screenshot in the same call"),
				"wait_change":           boolPropD("When capture_after=true, wait for screen pixels to change before capturing"),
				"change_timeout_ms":     intPropD("Max wait in ms for wait_change (default 5000)"),
				"settle_ms":             intPropD("Milliseconds to wait before capturing (default 80 when wait_change=false)"),
				"capture_scale":         numPropD("Post-action screenshot scale factor (default 0.5)"),
				"capture_active_window": boolPropD("Capture only active window after action"),
				"dry_run":               boolPropD("Simulate without emitting real input events"),
			}),
		},
		{
			Name:        "input_drag",
			Description: "Drag mouse from (x, y) to (x2, y2)",
			InputSchema: schema(map[string]any{
				"x":             intPropD("Start X coordinate"),
				"y":             intPropD("Start Y coordinate"),
				"x2":            intPropD("End X coordinate"),
				"y2":            intPropD("End Y coordinate"),
				"coord_space":   strPropD("Coordinate space: 'global' (default), 'window', or 'screen_capture'"),
				"screen_w":      intPropD("Optional logical desktop width"),
				"screen_h":      intPropD("Optional logical desktop height"),
				"active_window": boolPropD("Interpret coordinates relative to active window origin"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"speed":                 numPropD("Pointer speed multiplier"),
				"fast":                  boolPropD("Jump pointer directly without human-paced interpolation"),
				"button":                strPropD("Mouse button: left (default), right, middle"),
				"capture_after":         boolPropD("Wait to settle and return a post-action screenshot in the same call"),
				"wait_change":           boolPropD("When capture_after=true, wait for screen pixels to change before capturing"),
				"change_timeout_ms":     intPropD("Max wait in ms for wait_change (default 5000)"),
				"settle_ms":             intPropD("Milliseconds to wait before capturing (default 80 when wait_change=false)"),
				"capture_scale":         numPropD("Post-action screenshot scale factor (default 0.5)"),
				"capture_active_window": boolPropD("Capture only active window after action"),
				"dry_run":               boolPropD("Simulate without emitting real input events"),
			}, "x", "y", "x2", "y2"),
		},
		{
			Name:        "input_scroll",
			Description: "Scroll mouse wheel",
			InputSchema: schema(map[string]any{
				"delta":         intPropD("Scroll wheel delta (positive=up, negative=down)"),
				"expect_window": strPropD("Abort if active window class/title does not contain this substring"),
				"dry_run":       boolPropD("Simulate without emitting real input events"),
			}, "delta"),
		},
		{
			Name:        "input_sequence",
			Description: "Run batched input steps on one virtual device; enforces expect_window before each step",
			InputSchema: schema(map[string]any{
				"steps": map[string]any{
					"type":        "array",
					"description": "Ordered list of input steps",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action": map[string]any{
								"type":        "string",
								"enum":        []string{"type", "key", "move", "move_abs", "click", "click_at", "scroll", "sleep_ms"},
								"description": "Step action name",
							},
							"text":          strPropD("Text to type (for action=type)"),
							"combo":         strPropD("Key combo e.g. 'ctrl+c' (for action=key)"),
							"dx":            intPropD("Relative X delta in logical pixels (for action=move)"),
							"dy":            intPropD("Relative Y delta in logical pixels (for action=move)"),
							"x":             intPropD("Target logical X coordinate (for action=move_abs, click_at)"),
							"y":             intPropD("Target logical Y coordinate (for action=move_abs, click_at)"),
							"screen_w":      intPropD("Optional logical desktop width (omit or 0 to auto-resolve)"),
							"screen_h":      intPropD("Optional logical desktop height (omit or 0 to auto-resolve)"),
							"active_window": boolPropD("Interpret (x, y) relative to active window origin"),
							"button":        strPropD("Mouse button: left, right, middle (for action=click, click_at)"),
							"delta":         intPropD("Scroll delta: positive=up, negative=down (for action=scroll)"),
							"sleep_ms":      intPropD("Delay in milliseconds (for action=sleep_ms)"),
							"speed":         numPropD("Pointer speed multiplier for this step"),
						},
						"required": []string{"action"},
					},
				},
				"active_window":         boolPropD("Default active_window for move_abs/click_at steps"),
				"expect_window":         strPropD("Abort if active window class/title does not contain this substring"),
				"speed":                 numPropD("Default pointer speed multiplier"),
				"capture_after":         boolPropD("Wait to settle and return a post-action screenshot in the same call"),
				"wait_change":           boolPropD("When capture_after=true, wait for screen pixels to change before capturing"),
				"change_timeout_ms":     intPropD("Max wait in ms for wait_change (default 5000)"),
				"settle_ms":             intPropD("Milliseconds to wait before capturing (default 80 when wait_change=false)"),
				"capture_scale":         numPropD("Post-action screenshot scale factor (default 0.5)"),
				"capture_active_window": boolPropD("Capture only active window after action"),
				"dry_run":               boolPropD("Simulate without emitting real input events"),
			}, "steps"),
		},
		{
			Name:        "a11y_tree",
			Description: "Query AT-SPI2 accessibility tree for visible UI elements; returns ref IDs (e.g. 'e1') and global logical (cx, cy) screen coordinates",
			InputSchema: schema(map[string]any{
				"app":       strPropD("Case-insensitive application name substring filter"),
				"role":      strPropD("Case-insensitive role substring filter (e.g. button, link, text)"),
				"text":      strPropD("Case-insensitive accessible name/text substring filter"),
				"max_depth": intPropD("Maximum tree depth to traverse (default 12)"),
				"max_items": intPropD("Maximum matching nodes to return (default 80)"),
			}),
		},
		{
			Name:        "a11y_act",
			Description: "Invoke a semantic AT-SPI2 action (click/press/focus) on an element by ref from a11y_tree or dest+path",
			InputSchema: schema(map[string]any{
				"ref":    strPropD("Element ref from a11y_tree (e.g. 'e1')"),
				"dest":   strPropD("D-Bus destination (if ref omitted)"),
				"path":   strPropD("D-Bus object path (if ref omitted)"),
				"action": strPropD("Action name: 'click' (default), 'press', or 'focus'"),
			}),
		},
		{
			Name:        "screen_capture",
			Description: "Capture screen/region/active window via grim (JPEG q60 default). Returns image width/height AND logical_width/logical_height, origin_x/origin_y, scale. Multiply image (x, y) by logical_width/width before passing to input_click_at.",
			InputSchema: schema(map[string]any{
				"active_window":     boolPropD("Capture only the focused Hyprland window (origin_x, origin_y is its logical top-left)"),
				"region":            strPropD("Explicit grim region 'x,y wxh' in logical coordinates"),
				"format":            strPropD("Image format: jpeg (default) or png"),
				"quality":           intPropD("JPEG quality 1-100 (default 60)"),
				"scale":             numPropD("Downscale factor (e.g. 0.5); always convert image coords using logical_width/width"),
				"output_path":       strPropD("Optional file path to save the captured image"),
				"wait_change":       boolPropD("Wait until screen content changes before returning"),
				"change_timeout_ms": intPropD("Timeout in ms when wait_change=true"),
			}),
		},
		{Name: "clipboard_get", Description: "Read Wayland clipboard via wl-paste", InputSchema: schema(map[string]any{})},
		{Name: "clipboard_set", Description: "Write Wayland clipboard via wl-copy", InputSchema: schema(map[string]any{"text": strPropD("Text to write to clipboard")}, "text")},
		{
			Name:        "cdp_targets",
			Description: "List Chrome CDP targets",
			InputSchema: schema(map[string]any{
				"base_url": strPropD("CDP HTTP endpoint (default http://127.0.0.1:9222)"),
				"verbose":  boolPropD("Return full target fields"),
			}),
		},
		{
			Name:        "cdp_launch",
			Description: "Launch or attach to a CDP-enabled browser (helium-browser/chrome/chromium) so web tasks run in the background without stealing the user's cursor or keyboard",
			InputSchema: schema(map[string]any{
				"port":          intPropD("Remote debugging port (default 9222)"),
				"binary":        strPropD("Optional browser binary name"),
				"user_data_dir": strPropD("Optional profile directory (defaults to isolated ~/.config/tether/cdp-profile-<port>)"),
				"url":           strPropD("Optional initial URL to open"),
				"headless":      boolPropD("Launch headless (--headless=new) for completely invisible background automation"),
			}),
		},
		{
			Name:        "cdp_navigate",
			Description: "Navigate CDP target to a URL (optionally waiting for load/domcontentloaded)",
			InputSchema: schema(map[string]any{
				"ws_url":     strPropD("Explicit target WebSocket URL"),
				"target_id":  strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":   strPropD("CDP HTTP endpoint"),
				"url":        strPropD("Destination URL"),
				"wait_until": strPropD("Wait condition: 'none' (default), 'load', or 'domcontentloaded'"),
			}, "url"),
		},
		{
			Name:        "cdp_eval",
			Description: "Evaluate JavaScript expression in CDP target",
			InputSchema: schema(map[string]any{
				"ws_url":     strPropD("Explicit target WebSocket URL"),
				"target_id":  strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":   strPropD("CDP HTTP endpoint"),
				"expression": strPropD("JavaScript expression to evaluate"),
			}, "expression"),
		},
		{
			Name:        "cdp_dom_summary",
			Description: "Summarize visible DOM controls in viewport. Returns selector, viewport (x, y, w, h), and chrome_top. Pass selector or (x, y) to cdp_click, or add chrome_top to y for input_click_at.",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
			}),
		},
		{
			Name:        "cdp_click",
			Description: "Click a visible web element in 1 call by CSS selector or viewport (x, y) without opening a new tab",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"selector":  strPropD("CSS selector of element to click (preferred when available from cdp_dom_summary)"),
				"x":         numPropD("Viewport X coordinate in CSS pixels (used when selector is omitted)"),
				"y":         numPropD("Viewport Y coordinate in CSS pixels (used when selector is omitted)"),
				"button":    strPropD("Mouse button: left (default), right, middle"),
			}),
		},
		{
			Name:        "cdp_type",
			Description: "Type or fill text into the focused element or a CSS selector via CDP",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"text":      strPropD("Text to type or fill"),
				"selector":  strPropD("Optional CSS selector to focus, clear, and fill"),
				"submit":    boolPropD("Press Enter after typing/filling"),
			}, "text"),
		},
		{
			Name:        "cdp_press_key",
			Description: "Press a key (e.g. Enter, Tab, Escape, Backspace) via CDP",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"key":       strPropD("Key name (e.g. 'Enter', 'Tab', 'Escape')"),
			}, "key"),
		},
		{
			Name:        "cdp_scroll",
			Description: "Scroll the CDP target viewport by (delta_x, delta_y)",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"delta_x":   numPropD("Horizontal scroll delta"),
				"delta_y":   numPropD("Vertical scroll delta (positive=down, negative=up)"),
			}),
		},
		{
			Name:        "cdp_wait",
			Description: "Wait for a CSS selector or JS predicate expression to become truthy in CDP target",
			InputSchema: schema(map[string]any{
				"ws_url":     strPropD("Explicit target WebSocket URL"),
				"target_id":  strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":   strPropD("CDP HTTP endpoint"),
				"selector":   strPropD("CSS selector to wait for"),
				"expression": strPropD("JS predicate expression to wait for"),
				"timeout_ms": intPropD("Timeout in milliseconds (default 5000)"),
			}),
		},
		{
			Name:        "cdp_sequence",
			Description: "Run a batch of CDP steps (navigate, wait, click, type, press_key, scroll, eval, sleep_ms) in one continuous call",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"steps": map[string]any{
					"type":        "array",
					"description": "Ordered list of CDP steps",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action":     strPropD("Step action: navigate, wait, click, type, press_key, scroll, eval, sleep_ms"),
							"url":        strPropD("URL for navigate"),
							"wait_until": strPropD("load, domcontentloaded, or none (for navigate)"),
							"selector":   strPropD("CSS selector (for wait, click, type)"),
							"expression": strPropD("JS expression (for wait, eval)"),
							"text":       strPropD("Text to type/fill (for type)"),
							"submit":     boolPropD("Press Enter after typing (for type)"),
							"key":        strPropD("Key name (for press_key)"),
							"x":          numPropD("Viewport X (for click without selector)"),
							"y":          numPropD("Viewport Y (for click without selector)"),
							"delta_x":    numPropD("Horizontal scroll delta"),
							"delta_y":    numPropD("Vertical scroll delta"),
							"timeout_ms": intPropD("Wait timeout in ms"),
							"sleep_ms":   intPropD("Sleep duration in ms"),
						},
						"required": []string{"action"},
					},
				},
			}, "steps"),
		},
		{
			Name:        "cdp_screenshot",
			Description: "Capture JPEG/PNG screenshot via CDP",
			InputSchema: schema(map[string]any{
				"ws_url":    strPropD("Explicit target WebSocket URL"),
				"target_id": strPropD("Target ID or URL/title substring (defaults to first page)"),
				"base_url":  strPropD("CDP HTTP endpoint"),
				"format":    strPropD("Image format: jpeg (default), png, webp"),
				"quality":   intPropD("Compression quality 0-100"),
				"scale":     numPropD("Viewport scale factor"),
				"clip":      map[string]any{"type": "object", "description": "Optional ViewportClip {x, y, width, height, scale}"},
			}),
		},
	}
}
