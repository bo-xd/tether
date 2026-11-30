package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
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

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		res.ExitCode = -1
		return res, runCtx.Err()
	}

	if err != nil {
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
		omitted := len(s) - 2*half
		if omitted < 0 {
			omitted = 0
		}
		s = fmt.Sprintf("%s\n... [truncated %d bytes]\n%s", s[:half], omitted, s[len(s)-half:])
	}
	return s
}
