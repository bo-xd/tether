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
	"ai-control/internal/runner"
	"ai-control/internal/uinput"
)

const Version = "0.1.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code := runCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(code)
}

func runCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
		return cmdRun(ctx, args[1:], stdout, stderr)
	case "hypr":
		return cmdHypr(ctx, args[1:], stdout, stderr)
	case "input":
		return cmdInput(args[1:], stdout, stderr)
	case "cdp":
		return cmdCDP(ctx, args[1:], stdout, stderr)
	case "mcp":
		srv := mcp.NewServer()
		if err := srv.Serve(ctx, stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "mcp error: %v\n", err)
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
  run     Execute a command or shell snippet (--timeout 30s, --cwd dir, --shell)
  hypr    Hyprland IPC (workspaces, clients, activewindow, monitors, dispatch <args...>)
  input   Virtual keyboard/mouse via /dev/uinput (--dry-run, type, key, move, click, scroll)
  cdp     Chrome DevTools Protocol (--port 9222, version, targets, navigate, eval, screenshot)
  mcp     Start stdio JSON-RPC 2.0 MCP server
  version Print version
  help    Show this help
`)
}

func cmdRun(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Duration("timeout", runner.DefaultTimeout, "command timeout")
	cwd := fs.String("cwd", "", "working directory")
	shell := fs.Bool("shell", false, "run via /bin/sh -c")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "run: missing command")
		return 2
	}

	req := runner.Request{
		Command: rest[0],
		Args:    rest[1:],
		Shell:   *shell,
		Dir:     *cwd,
		Timeout: *timeout,
	}
	if *shell && len(rest) > 1 {
		req.Command = strings.Join(rest, " ")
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

func cmdHypr(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "hypr: missing subcommand (workspaces|clients|activewindow|monitors|dispatch)")
		return 2
	}
	c, err := hypr.NewClient()
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	switch args[0] {
	case "workspaces", "clients", "activewindow", "monitors":
		raw, err := c.QueryJSON(ctx, args[0])
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s\n", raw)
		return 0
	case "dispatch":
		if len(args) < 2 {
			fmt.Fprintln(stderr, "hypr dispatch: missing dispatcher")
			return 2
		}
		if err := c.Dispatch(ctx, args[1], args[2:]...); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "ok")
		return 0
	default:
		fmt.Fprintf(stderr, "hypr: unknown subcommand %q\n", args[0])
		return 2
	}
}

func cmdInput(args []string, stdout, stderr io.Writer) int {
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
	case "click":
		btn := "left"
		if len(rest) >= 2 {
			btn = rest[1]
		}
		err = dev.Click(btn)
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

func cmdCDP(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cdp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", 9222, "Chrome remote debugging port")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "cdp: missing subcommand (version|targets|navigate|eval|screenshot)")
		return 2
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", *port)

	switch rest[0] {
	case "version":
		ver, err := cdp.VersionInfo(ctx, baseURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s\n", ver)
		return 0
	case "targets":
		targets, err := cdp.ListTargets(ctx, baseURL)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		_ = json.NewEncoder(stdout).Encode(targets)
		return 0
	case "navigate", "eval", "screenshot":
		if len(rest) < 2 {
			fmt.Fprintf(stderr, "cdp %s: missing target id\n", rest[0])
			return 2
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
		case "screenshot":
			if len(rest) < 3 {
				fmt.Fprintln(stderr, "cdp screenshot: missing output path")
				return 2
			}
			b64, err := conn.Screenshot(ctx)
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
