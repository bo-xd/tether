package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	DefaultTimeout        = 30 * time.Second
	DefaultMaxOutputBytes = 4096
	DefaultMaxOutputLines = 100
)

// Request describes a command or shell execution request.
type Request struct {
	Command    string        `json:"command"`
	Args       []string      `json:"args,omitempty"`
	Shell      bool          `json:"shell,omitempty"`
	Dir        string        `json:"dir,omitempty"`
	Timeout    time.Duration `json:"timeout,omitempty"`
	Env        []string      `json:"env,omitempty"`
	MaxBytes   int           `json:"max_bytes,omitempty"`
	MaxLines   int           `json:"max_lines,omitempty"`
	FullOutput bool          `json:"full_output,omitempty"`
}

// Result holds the captured output and status of a command execution.
type Result struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"duration_ms"`
	TimedOut   bool   `json:"timed_out"`
}

// Run executes the requested command with timeout and captures stdout/stderr.
func Run(ctx context.Context, req Request) (Result, error) {
	if req.Command == "" {
		return Result{ExitCode: -1}, errors.New("runner: empty command")
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if req.Shell {
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", req.Command)
	} else {
		cmd = exec.CommandContext(runCtx, req.Command, req.Args...)
	}
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	if len(req.Env) > 0 {
		cmd.Env = append(cmd.Environ(), req.Env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	outStr := stdout.String()
	errStr := stderr.String()
	if !req.FullOutput {
		maxBytes := req.MaxBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxOutputBytes
		}
		maxLines := req.MaxLines
		if maxLines <= 0 {
			maxLines = DefaultMaxOutputLines
		}
		outStr = TruncateHeadTail(outStr, maxBytes, maxLines)
		errStr = TruncateHeadTail(errStr, maxBytes, maxLines)
	}

	res := Result{
		Stdout:     outStr,
		Stderr:     errStr,
		DurationMs: elapsed.Milliseconds(),
	}

	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.TimedOut = true
			res.ExitCode = -1
			return res, runCtx.Err()
		}
		if runCtx.Err() != nil {
			res.ExitCode = -1
			return res, runCtx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		res.ExitCode = -1
		return res, err
	}

	return res, nil
}

// TruncateHeadTail keeps the head and tail of s when it exceeds maxBytes or maxLines.
func TruncateHeadTail(s string, maxBytes, maxLines int) string {
	if s == "" {
		return s
	}
	if maxLines > 0 {
		lines := strings.Split(s, "\n")
		if len(lines) > maxLines {
			headCount := maxLines / 2
			tailCount := maxLines - headCount
			head := strings.Join(lines[:headCount], "\n")
			tail := strings.Join(lines[len(lines)-tailCount:], "\n")
			omittedBytes := len(s) - len(head) - len(tail)
			if omittedBytes < 0 {
				omittedBytes = 0
			}
			s = fmt.Sprintf("%s\n... [truncated %d bytes]\n%s", head, omittedBytes, tail)
		}
	}
	if maxBytes > 0 && len(s) > maxBytes {
		half := maxBytes / 2
		if half < 1 {
			half = 1
		}
		headEnd := half
		tailStart := len(s) - half
		if utf8.ValidString(s) {
			for headEnd > 0 && !utf8.RuneStart(s[headEnd]) {
				headEnd--
			}
			for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
				tailStart++
			}
		}
		if tailStart < headEnd {
			tailStart = headEnd
		}
		omitted := tailStart - headEnd
		s = fmt.Sprintf("%s\n... [truncated %d bytes]\n%s", s[:headEnd], omitted, s[tailStart:])
	}
	return s
}
