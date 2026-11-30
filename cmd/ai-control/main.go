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

	"ai-control/internal/cdp"
	"ai-control/internal/hypr"
	"ai-control/internal/mcp"
	"ai-control/internal/policy"
	"ai-control/internal/runner"
	"ai-control/internal/screen"
	"ai-control/internal/tray"
	"ai-control/internal/uinput"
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
		fmt.Fprintf(stdout, "ai-control %s\n", Version)
		return 0
	case "run":
		return cmdRun(ctx, pm, args[1:], stdout, stderr)
	case "hypr":
		return cmdHypr(ctx, pm, args[1:], stdout, stderr)
	case "input":
		return cmdInput(ctx, pm, args[1:], stdout, stderr)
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
	fmt.Fprint(w, `ai-control - zero-dependency Linux/Hyprland/CDP laptop control CLI

Usage:
  ai-control <command> [options] [args]

Commands:
  run     Execute a command or shell snippet (--timeout 30s, --cwd dir, --shell, --full-output)
  hypr    Hyprland IPC (--verbose, workspaces, clients, activewindow, monitors, dispatch <args...>)
  input   Virtual keyboard/mouse via /dev/uinput (--dry-run, type, key, move, move-abs, click, click-at, scroll)
  screen  Capture screen/region/active window via grim (--active-window, --region, --format, --quality, --scale, --output, --base64)
  cdp     Chrome DevTools Protocol (--port 9222, --verbose, version, targets, navigate, eval, dom-summary, screenshot)
  mcp     Start stdio JSON-RPC 2.0 MCP server (policy-enforced)
  tray    Start system tray + local settings WebUI + control socket daemon
  version Print version
  help    Show this help
`)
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
	c, err := hypr.NewClient()
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	switch rest[0] {
	case "workspaces", "clients", "activewindow", "monitors":
		if pm != nil {
			if err := pm.CheckHypr(rest[0], false); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		raw, err := c.QueryCompact(ctx, rest[0], *verbose)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if pm != nil && rest[0] == "clients" {
			if filtered, fErr := pm.FilterClients(raw); fErr == nil {
				raw = filtered
			}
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

func cmdInput(ctx context.Context, pm *policy.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "record events without opening /dev/uinput")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "input: missing action (type|key|move|click|scroll)")
		return 2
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

	dev, err := uinput.OpenVirtualDevice("ai-control-cli", *dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	defer dev.Close()

	switch rest[0] {
	case "type":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input type: missing text")
			return 2
		}
		err = dev.TypeText(strings.Join(rest[1:], " "))
	case "key":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "input key: missing combo")
			return 2
		}
		err = dev.KeyCombo(rest[1])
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
		err = dev.MoveRel(int32(dx), int32(dy))
	case "move-abs":
		if len(rest) < 5 {
			fmt.Fprintln(stderr, "input move-abs: expected <x> <y> <w> <h>")
			return 2
		}
		x, ex := strconv.ParseInt(rest[1], 10, 32)
		y, ey := strconv.ParseInt(rest[2], 10, 32)
		w, ew := strconv.ParseInt(rest[3], 10, 32)
		h, eh := strconv.ParseInt(rest[4], 10, 32)
		if ex != nil || ey != nil || ew != nil || eh != nil {
			fmt.Fprintln(stderr, "input move-abs: x, y, w, h must be integers")
			return 2
		}
		err = dev.MoveAbs(int32(x), int32(y), int32(w), int32(h))
	case "click":
		btn := "left"
		if len(rest) >= 2 {
			btn = rest[1]
		}
		err = dev.Click(btn)
	case "click-at":
		if len(rest) < 5 {
			fmt.Fprintln(stderr, "input click-at: expected <x> <y> <w> <h> [button]")
			return 2
		}
		x, ex := strconv.ParseInt(rest[1], 10, 32)
		y, ey := strconv.ParseInt(rest[2], 10, 32)
		w, ew := strconv.ParseInt(rest[3], 10, 32)
		h, eh := strconv.ParseInt(rest[4], 10, 32)
		if ex != nil || ey != nil || ew != nil || eh != nil {
			fmt.Fprintln(stderr, "input click-at: x, y, w, h must be integers")
			return 2
		}
		btn := "left"
		if len(rest) >= 6 {
			btn = rest[5]
		}
		err = dev.ClickAt(int32(x), int32(y), int32(w), int32(h), btn)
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
		err = dev.Scroll(int32(delta))
	default:
		fmt.Fprintf(stderr, "input: unknown action %q\n", rest[0])
		return 2
	}

	if err != nil {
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
		if len(rest) < 2 {
			fmt.Fprintf(stderr, "cdp %s: missing target id\n", rest[0])
			return 2
		}
		isMut := rest[0] == "navigate" || rest[0] == "eval"
		targetURL := ""
		if rest[0] == "navigate" && len(rest) >= 3 {
			targetURL = rest[2]
		}
		if pm != nil {
			if err := pm.CheckCDP(rest[0], targetURL, isMut); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			if err := checkActiveWindowCLI(ctx, pm); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}

		targets, err := cdp.ListTargets(ctx, baseURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		var wsURL string
		for _, t := range targets {
			if t.ID == rest[1] {
				wsURL = t.WebSocketDebuggerURL
				break
			}
		}
		if wsURL == "" {
			fmt.Fprintf(stderr, "cdp: target %q not found\n", rest[1])
			return 1
		}
		conn, err := cdp.Connect(ctx, wsURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		defer conn.Close()

		switch rest[0] {
		case "navigate":
			if len(rest) < 3 {
				fmt.Fprintln(stderr, "cdp navigate: missing url")
				return 2
			}
			res, err := conn.Navigate(ctx, rest[2])
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "%s\n", res)
		case "eval":
			if len(rest) < 3 {
				fmt.Fprintln(stderr, "cdp eval: missing expression")
				return 2
			}
			res, err := conn.Evaluate(ctx, strings.Join(rest[2:], " "))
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
			if len(rest) < 3 {
				fmt.Fprintln(stderr, "cdp screenshot: missing output path")
				return 2
			}
			format := "jpeg"
			if strings.HasSuffix(strings.ToLower(rest[2]), ".png") {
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
			if err := os.WriteFile(rest[2], raw, 0644); err != nil {
				fmt.Fprintf(stderr, "write screenshot: %v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "saved %s (%d bytes)\n", rest[2], len(raw))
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
		ActiveWindow: *activeWin,
		Region:       *region,
		Format:       *format,
		Quality:      *quality,
		Scale:        *scale,
		OutputPath:   *output,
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
