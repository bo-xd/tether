package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"tether/internal/a11y"
	"tether/internal/agent"
	"tether/internal/cdp"
	"tether/internal/hypr"
	"tether/internal/mcp"
	"tether/internal/policy"
	"tether/internal/runner"
	"tether/internal/screen"
	"tether/internal/tray"
	"tether/internal/uinput"
)

const Version = "0.2.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pm, err := policy.LoadOrCreate("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "policy init error: %v\n", err)
		os.Exit(1)
	}

	code := runCLI(ctx, pm, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(code)
}

func runCLI(ctx context.Context, pm *policy.Manager, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "tether %s\n", Version)
		return 0
	case "run":
		return cmdRun(ctx, pm, args[1:], stdout, stderr)
	case "hypr":
		return cmdHypr(ctx, pm, args[1:], stdout, stderr)
	case "input":
		return cmdInput(ctx, pm, args[1:], stdin, stdout, stderr)
	case "screen":
		return cmdScreen(ctx, pm, args[1:], stdout, stderr)
	case "cdp":
		return cmdCDP(ctx, pm, args[1:], stdout, stderr)
	case "mcp":
		srv := mcp.NewServerWithPolicy(pm)
		if err := srv.Serve(ctx, stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "mcp error: %v\n", err)
			return 1
		}
		return 0
	case "agent":
		return cmdAgent(ctx, pm, args[1:], stdout, stderr)
	case "a11y":
		return cmdA11y(ctx, pm, args[1:], stdout, stderr)
	case "tray":
		if err := tray.Run(ctx); err != nil && err != context.Canceled {
			fmt.Fprintf(stderr, "tray error: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `tether - zero-dependency Linux/Hyprland/CDP laptop control CLI

Usage:
  tether <command> [options] [args]

Commands:
  run     Execute a command or shell snippet (--timeout 30s, --cwd dir, --shell, --json, --full-output)
  hypr    Hyprland IPC (--verbose, workspaces, clients, activewindow, monitors, dispatch <args...>)
  input   Virtual keyboard/mouse via /dev/uinput (--dry-run, --delay-ms, --speed, --expect-window, --active-window, type, key, move, move-abs, click, click-at, scroll, sequence)
  screen  Capture screen/region/active window via grim (--active-window, --region, --format, --quality, --scale, --output, --base64, --wait-change)
  cdp     Chrome DevTools Protocol (--port 9222, --verbose, version, targets, navigate, eval, dom-summary, screenshot)
  a11y    Query AT-SPI2 accessibility tree (--app substr, --role substr, --text substr, --max-depth 12, --max-items 80)
  mcp     Start stdio JSON-RPC 2.0 MCP server (policy-enforced)
  agent   Run fast in-process autonomous agent loop (--model, --base-url, --max-steps, <goal...>)
  tray    Start system tray + local settings WebUI + control socket daemon
  version Print version
  help    Show this help
`)
}

func cmdAgent(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("base-url", "", "OpenAI-compatible API base URL (or TETHER_LLM_BASE_URL)")
	apiKey := fs.String("api-key", "", "API key (or TETHER_LLM_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY)")
	model := fs.String("model", "", "Model name (or TETHER_LLM_MODEL)")
	maxSteps := fs.Int("max-steps", 25, "Maximum agent loop steps")
	cdpPort := fs.Int("cdp-port", 9222, "Chrome CDP port")
	quiet := fs.Bool("quiet", false, "Suppress per-step progress logs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	goal := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if goal == "" {
		fmt.Fprintln(stderr, "agent: missing goal")
		return 2
	}

	srv := mcp.NewServerWithPolicy(pm)
	if *cdpPort > 0 {
		srv.CDPBaseURL = fmt.Sprintf("http://127.0.0.1:%d", *cdpPort)
	}
	defer srv.Close()

	var logW io.Writer = stderr
	if *quiet {
		logW = nil
	}
	out, err := agent.Run(ctx, srv, agent.Config{
		BaseURL:  *baseURL,
		APIKey:   *apiKey,
		Model:    *model,
		MaxSteps: *maxSteps,
		Log:      logW,
	}, goal)
	if err != nil {
		fmt.Fprintf(stderr, "agent error: %v\n", err)
		return 1
	}
	if out != "" {
		fmt.Fprintln(stdout, out)
	}
	return 0
}

func cmdA11y(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("a11y", flag.ContinueOnError)
	fs.SetOutput(stderr)
	app := fs.String("app", "", "filter by application name substring")
	role := fs.String("role", "", "filter by accessible role substring (e.g. button, entry)")
	text := fs.String("text", "", "filter by accessible name/text substring")
	maxDepth := fs.Int("max-depth", 12, "maximum tree depth")
	maxItems := fs.Int("max-items", 80, "maximum elements to return")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if pm != nil {
		class, title := activeWindowMetaCLI(ctx)
		if err := pm.CheckScreen(class, title); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if *app != "" && pm.IsWindowDenied(*app, "") {
			fmt.Fprintf(stderr, "policy denied (screen): app %q is restricted\n", *app)
			return 1
		}
	}
	nodes, err := a11y.QueryTree(ctx, a11y.Options{
		App:      *app,
		Role:     *role,
		Text:     *text,
		MaxDepth: *maxDepth,
		MaxItems: *maxItems,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if pm != nil {
		nodes = filterDeniedA11yNodes(pm, nodes)
	}
	enc := json.NewEncoder(stdout)
	if err := enc.Encode(nodes); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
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

func cmdRun(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Duration("timeout", runner.DefaultTimeout, "command timeout")
	cwd := fs.String("cwd", "", "working directory")
	shell := fs.Bool("shell", false, "run via /bin/sh -c")
	asJSON := fs.Bool("json", false, "output JSON")
	fullOutput := fs.Bool("full-output", false, "disable head+tail output truncation")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "run: missing command")
		return 2
	}

	fullCmd := strings.Join(rest, " ")
	if pm != nil {
		if err := pm.CheckExec(fullCmd, *cwd); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
	}

	req := runner.Request{
		Command:    rest[0],
		Args:       rest[1:],
		Shell:      *shell,
		Dir:        *cwd,
		Timeout:    *timeout,
		FullOutput: *fullOutput,
	}
	if pm != nil {
		cfg := pm.Config()
		req.MaxBytes = cfg.MaxOutputBytes
		req.MaxLines = cfg.MaxOutputLines
	}
	if *shell && len(rest) > 1 {
		req.Command = fullCmd
		req.Args = nil
	}

	res, err := runner.Run(ctx, req)
	if *asJSON {
		_ = json.NewEncoder(stdout).Encode(res)
	} else {
		if res.Stdout != "" {
			fmt.Fprint(stdout, res.Stdout)
		}
		if res.Stderr != "" {
			fmt.Fprint(stderr, res.Stderr)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "run error: %v\n", err)
		if res.ExitCode != 0 {
			return res.ExitCode
		}
		return 1
	}
	return res.ExitCode
}

func cmdHypr(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hypr", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("verbose", false, "return raw uncompacted Hyprland JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "hypr: missing subcommand (workspaces|clients|activewindow|monitors|dispatch)")
		return 2
	}
	switch rest[0] {
	case "workspaces", "clients", "activewindow", "monitors":
		if pm != nil {
			if err := pm.CheckHypr(rest[0], false); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		c, err := hypr.NewClient()
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		raw, err := c.QueryCompact(ctx, rest[0], *verbose)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if pm != nil && rest[0] == "clients" {
			filtered, fErr := pm.FilterClients(raw)
			if fErr != nil {
				fmt.Fprintf(stderr, "%v\n", fErr)
				return 1
			}
			raw = filtered
		}
		if pm != nil && rest[0] == "activewindow" {
			var win struct {
				Class string `json:"class"`
				Title string `json:"title"`
			}
			if json.Unmarshal(raw, &win) == nil && pm.IsWindowDenied(win.Class, win.Title) {
				fmt.Fprintf(stderr, "policy denied (hypr): active window %q is restricted\n", win.Class)
				return 1
			}
		}
		fmt.Fprintf(stdout, "%s\n", raw)
		return 0
	case "dispatch":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "hypr dispatch: missing dispatcher")
			return 2
		}
		if pm != nil {
			if err := pm.CheckHypr("dispatch "+rest[1], true); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		c, err := hypr.NewClient()
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if err := c.Dispatch(ctx, rest[1], rest[2:]...); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "ok")
		return 0
	default:
		fmt.Fprintf(stderr, "hypr: unknown subcommand %q\n", rest[0])
		return 2
	}
}

func cmdInput(ctx context.Context, pm *policy.Manager, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "record events without opening /dev/uinput")
	delayMs := fs.Int("delay-ms", -1, "inter-key delay in ms for type (-1 uses human-paced default)")
	speed := fs.Float64("speed", 0, "pointer speed multiplier (0 uses policy input_speed)")
	expectWindow := fs.String("expect-window", "", "abort unless active window class/title contains this substring")
	activeWin := fs.Bool("active-window", false, "interpret move-abs/click-at coordinates relative to active window")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "input: missing action (type|key|move|click|scroll)")
		return 2
	}

	req := tray.InputRequest{Kind: rest[0], ExpectWindow: *expectWindow, ActiveWindow: *activeWin, Speed: *speed, DryRun: *dryRun}
	switch rest[0] {
	case "type":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input type: missing text")
			return 2
		}
		req.Text = strings.Join(rest[1:], " ")
		if *delayMs >= 0 {
			d := *delayMs
			req.DelayMs = &d
		}
	case "key":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input key: missing combo")
			return 2
		}
		req.Combo = rest[1]
	case "move":
		if len(rest) < 3 {
			fmt.Fprintln(stderr, "input move: expected <dx> <dy>")
			return 2
		}
		dx, errX := strconv.ParseInt(rest[1], 10, 32)
		dy, errY := strconv.ParseInt(rest[2], 10, 32)
		if errX != nil || errY != nil {
			fmt.Fprintln(stderr, "input move: dx and dy must be integers")
			return 2
		}
		req.DX = int32(dx)
		req.DY = int32(dy)
	case "move-abs":
		if len(rest) < 3 || len(rest) == 4 {
			fmt.Fprintln(stderr, "input move-abs: expected <x> <y> [<w> <h>]")
			return 2
		}
		x, ex := strconv.ParseInt(rest[1], 10, 32)
		y, ey := strconv.ParseInt(rest[2], 10, 32)
		if ex != nil || ey != nil {
			fmt.Fprintln(stderr, "input move-abs: x, y must be integers")
			return 2
		}
		var w, h int64
		if len(rest) >= 5 {
			var ew, eh error
			w, ew = strconv.ParseInt(rest[3], 10, 32)
			h, eh = strconv.ParseInt(rest[4], 10, 32)
			if ew != nil || eh != nil {
				fmt.Fprintln(stderr, "input move-abs: w, h must be integers")
				return 2
			}
		}
		req.X = int32(x)
		req.Y = int32(y)
		req.ScreenW = int32(w)
		req.ScreenH = int32(h)
	case "click":
		req.Button = "left"
		if len(rest) >= 2 {
			req.Button = rest[1]
		}
	case "click-at":
		if len(rest) < 3 {
			fmt.Fprintln(stderr, "input click-at: expected <x> <y> [<w> <h>] [button]")
			return 2
		}
		x, ex := strconv.ParseInt(rest[1], 10, 32)
		y, ey := strconv.ParseInt(rest[2], 10, 32)
		if ex != nil || ey != nil {
			fmt.Fprintln(stderr, "input click-at: x, y must be integers")
			return 2
		}
		var w, h int64
		btn := "left"
		switch {
		case len(rest) == 4:
			if _, errInt := strconv.ParseInt(rest[3], 10, 32); errInt == nil {
				fmt.Fprintln(stderr, "input click-at: expected <x> <y> [<w> <h>] [button]")
				return 2
			}
			btn = rest[3]
		case len(rest) >= 5:
			var ew, eh error
			w, ew = strconv.ParseInt(rest[3], 10, 32)
			h, eh = strconv.ParseInt(rest[4], 10, 32)
			if ew != nil || eh != nil {
				fmt.Fprintln(stderr, "input click-at: w, h must be integers")
				return 2
			}
			if len(rest) >= 6 {
				btn = rest[5]
			}
		}
		req.X = int32(x)
		req.Y = int32(y)
		req.ScreenW = int32(w)
		req.ScreenH = int32(h)
		req.Button = btn
	case "scroll":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input scroll: expected <delta>")
			return 2
		}
		delta, errD := strconv.ParseInt(rest[1], 10, 32)
		if errD != nil {
			fmt.Fprintln(stderr, "input scroll: delta must be an integer")
			return 2
		}
		req.Delta = int32(delta)
	case "sequence":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input sequence: expected <json-array> or - for stdin")
			return 2
		}
		rawSeq := rest[1]
		if rawSeq == "-" {
			b, errRead := io.ReadAll(stdin)
			if errRead != nil {
				fmt.Fprintf(stderr, "input sequence: read stdin: %v\n", errRead)
				return 2
			}
			rawSeq = string(b)
		}
		var steps []uinput.SequenceStep
		if errJSON := json.Unmarshal([]byte(rawSeq), &steps); errJSON != nil {
			fmt.Fprintf(stderr, "input sequence: invalid JSON: %v\n", errJSON)
			return 2
		}
		req.Steps = steps
	default:
		fmt.Fprintf(stderr, "input: unknown action %q\n", rest[0])
		return 2
	}

	if !*dryRun {
		if handled, err := tray.ForwardInput(ctx, "", req); handled {
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			fmt.Fprintln(stdout, "ok")
			return 0
		}
	}

	if pm != nil {
		if err := pm.CheckUinput(rest[0]); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if err := checkActiveWindowCLI(ctx, pm); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
	}

	dev, err := uinput.OpenVirtualDevice("tether-cli", *dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	defer dev.Close()
	if pm != nil {
		if spd := pm.Config().InputSpeed; spd > 0 {
			dev.Speed = spd
		}
		if !*dryRun {
			action := rest[0]
			dev.AbortCheck = func() error {
				return pm.CheckUinput(action)
			}
		}
	}

	if !*dryRun {
		if *expectWindow != "" {
			hc, err := hypr.NewClient()
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			if err := hc.CheckActiveWindowMatches(ctx, *expectWindow); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		if hc, err := hypr.NewClient(); err == nil {
			if cx, cy, err := hc.CursorPos(ctx); err == nil {
				if minX, minY, _, _, gerr := hc.DesktopGeometry(ctx); gerr == nil {
					cx -= minX
					cy -= minY
				}
				dev.SetCursorPos(cx, cy)
			}
		}
	}

	if err := tray.ResolveInputOffsets(ctx, &req); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	if err := tray.ExecuteInput(dev, req); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if *dryRun {
		fmt.Fprintf(stdout, "dry-run: %d events\n", len(dev.Events))
	} else {
		fmt.Fprintln(stdout, "ok")
	}
	return 0
}

func cmdCDP(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cdp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", 9222, "Chrome remote debugging port")
	verbose := fs.Bool("verbose", false, "include non-page targets")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *port <= 0 || *port > 65535 {
		fmt.Fprintf(stderr, "cdp: invalid port %d\n", *port)
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "cdp: missing subcommand (version|targets|navigate|eval|dom-summary|screenshot)")
		return 2
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	switch rest[0] {
	case "version":
		if pm != nil {
			if err := pm.CheckCDP("version", "", false); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		ver, err := cdp.VersionInfo(ctx, baseURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s\n", ver)
		return 0
	case "targets":
		if pm != nil {
			if err := pm.CheckCDP("targets", "", false); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		targets, err := cdp.ListTargetsFiltered(ctx, baseURL, *verbose)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		_ = json.NewEncoder(stdout).Encode(targets)
		return 0
	case "navigate", "eval", "dom-summary", "screenshot":
		var targetQuery, navURL, evalExpr, shotPath string
		switch rest[0] {
		case "dom-summary":
			if len(rest) >= 2 {
				targetQuery = rest[1]
			}
		case "eval":
			if len(rest) < 2 {
				fmt.Fprintln(stderr, "cdp eval: missing expression")
				return 2
			}
			if len(rest) == 2 {
				evalExpr = rest[1]
			} else {
				targetQuery = rest[1]
				evalExpr = strings.Join(rest[2:], " ")
			}
		case "screenshot":
			if len(rest) < 2 {
				fmt.Fprintln(stderr, "cdp screenshot: missing output path")
				return 2
			}
			if len(rest) == 2 {
				shotPath = rest[1]
			} else {
				targetQuery = rest[1]
				shotPath = rest[2]
			}
		case "navigate":
			if len(rest) < 2 {
				fmt.Fprintln(stderr, "cdp navigate: missing url")
				return 2
			}
			if len(rest) == 2 {
				if strings.Contains(rest[1], "://") || rest[1] == "about:blank" {
					navURL = rest[1]
				} else {
					fmt.Fprintln(stderr, "cdp navigate: missing url")
					return 2
				}
			} else {
				targetQuery = rest[1]
				navURL = rest[2]
			}
		}

		isMut := rest[0] == "navigate" || rest[0] == "eval"
		if pm != nil {
			if err := pm.CheckCDP(rest[0], navURL, isMut); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			if err := checkActiveWindowCLI(ctx, pm); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}

		target, err := cdp.ResolveTarget(ctx, baseURL, targetQuery)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if pm != nil {
			if err := pm.CheckCDP(rest[0], target.URL, isMut); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			if target.URL == "" && len(pm.Config().CDPAllowDomains) > 0 {
				fmt.Fprintf(stderr, "policy denied (cdp): target URL is empty while cdp_allow_domains is active\n")
				return 1
			}
		}
		if target.WebSocketDebuggerURL == "" {
			fmt.Fprintf(stderr, "cdp: target %q has no websocket debugger url\n", target.ID)
			return 1
		}
		conn, err := cdp.Connect(ctx, target.WebSocketDebuggerURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		defer conn.Close()

		switch rest[0] {
		case "navigate":
			res, err := conn.Navigate(ctx, navURL)
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "%s\n", res)
		case "eval":
			res, err := conn.Evaluate(ctx, evalExpr)
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "%s\n", res)
		case "dom-summary":
			res, err := conn.DOMSummary(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "%s\n", res)
		case "screenshot":
			format := "jpeg"
			if strings.HasSuffix(strings.ToLower(shotPath), ".png") {
				format = "png"
			}
			b64, err := conn.CaptureScreenshot(ctx, &cdp.ScreenshotOptions{Format: format, Quality: 60})
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				fmt.Fprintf(stderr, "decode screenshot: %v\n", err)
				return 1
			}
			if err := os.WriteFile(shotPath, raw, 0644); err != nil {
				fmt.Fprintf(stderr, "write screenshot: %v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "saved %s (%d bytes)\n", shotPath, len(raw))
		}
		return 0
	default:
		fmt.Fprintf(stderr, "cdp: unknown subcommand %q\n", rest[0])
		return 2
	}
}

func checkActiveWindowCLI(ctx context.Context, pm *policy.Manager) error {
	c, err := hypr.NewClient()
	if err != nil {
		return nil
	}
	raw, err := c.ActiveWindow(ctx)
	if err != nil {
		return nil
	}
	var win struct {
		Class string `json:"class"`
		Title string `json:"title"`
	}
	if json.Unmarshal(raw, &win) == nil && pm.IsWindowDenied(win.Class, win.Title) {
		return fmt.Errorf("policy denied: active window %q is restricted", win.Class)
	}
	return nil
}

func cmdScreen(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("screen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	activeWin := fs.Bool("active-window", false, "capture active Hyprland window")
	region := fs.String("region", "", "region 'x,y wxh'")
	format := fs.String("format", "jpeg", "image format (jpeg|png)")
	quality := fs.Int("quality", 60, "JPEG quality (1-100)")
	scale := fs.Float64("scale", 1.0, "scale factor (e.g. 0.5)")
	output := fs.String("output", "", "write image to file path")
	b64Out := fs.Bool("base64", false, "print JSON with base64 image data")
	waitChange := fs.Bool("wait-change", false, "wait until the captured region changes before returning")
	changeTimeout := fs.Int("change-timeout-ms", 5000, "max wait in ms for --wait-change")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if pm != nil {
		class, title := activeWindowMetaCLI(ctx)
		if err := pm.CheckScreen(class, title); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
	}

	res, err := screen.Capture(ctx, screen.Options{
		ActiveWindow:    *activeWin,
		Region:          *region,
		Format:          *format,
		Quality:         *quality,
		Scale:           *scale,
		OutputPath:      *output,
		WaitChange:      *waitChange,
		ChangeTimeoutMs: *changeTimeout,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	if *b64Out || *output == "" {
		if !*b64Out {
			res.Base64 = ""
		}
		_ = json.NewEncoder(stdout).Encode(res)
	} else {
		fmt.Fprintf(stdout, "saved %s (%dx%d, %s, %d bytes)\n", *output, res.Width, res.Height, res.Format, res.Bytes)
	}
	return 0
}

func activeWindowMetaCLI(ctx context.Context) (string, string) {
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
