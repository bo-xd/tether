package runner

import (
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

	// Per-stream capture bounds (head + tail each) so a runaway command such
	// as `yes` cannot exhaust memory before its timeout fires.
	captureSideBytes     = 1 << 20  // truncated mode: 1 MiB head + 1 MiB tail
	fullCaptureSideBytes = 32 << 20 // full_output: 32 MiB head + 32 MiB tail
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
		// Args are appended to the script rather than silently dropped
		// (sh -c would otherwise bind them to $0, $1, ...).
		script := req.Command
		if len(req.Args) > 0 {
			script += " " + strings.Join(req.Args, " ")
		}
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", script)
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

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	maxLines := req.MaxLines
	if maxLines <= 0 {
		maxLines = DefaultMaxOutputLines
	}
	side := max(captureSideBytes, maxBytes)
	if req.FullOutput {
		side = fullCaptureSideBytes
	}
	stdout := &capBuffer{limit: side}
	stderr := &capBuffer{limit: side}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	var outStr, errStr string
	if req.FullOutput {
		outStr, errStr = stdout.String(), stderr.String()
	} else {
		outStr = stdout.truncated(maxBytes, maxLines)
		errStr = stderr.truncated(maxBytes, maxLines)
	}

	res := Result{
		Stdout:     outStr,
		Stderr:     errStr,
		DurationMs: elapsed.Milliseconds(),
	}

	// The command itself exited successfully, but a background child it
	// spawned (e.g. `app &`) still holds stdout/stderr open. That is a normal
	// way to launch GUI apps, not a failure: report the command's own status.
	if errors.Is(err, exec.ErrWaitDelay) && runCtx.Err() == nil && cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
		return res, nil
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

// capBuffer is an io.Writer that keeps at most limit bytes from the start of a
// stream plus (roughly) the last limit bytes, counting what it drops in between.
type capBuffer struct {
	limit   int
	head    []byte
	tail    []byte
	dropped int64
}

func (b *capBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.limit - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if len(p) >= b.limit {
		b.dropped += int64(len(b.tail) + len(p) - b.limit)
		b.tail = append(b.tail[:0], p[len(p)-b.limit:]...)
		return n, nil
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > 2*b.limit {
		drop := len(b.tail) - b.limit
		b.dropped += int64(drop)
		b.tail = append(b.tail[:0], b.tail[drop:]...)
	}
	return n, nil
}

// String returns everything kept, with a marker where bytes were dropped.
func (b *capBuffer) String() string {
	if b.dropped == 0 {
		return string(b.head) + string(b.tail)
	}
	return fmt.Sprintf("%s\n... [truncated %d bytes]\n%s", b.head, b.dropped, b.tail)
}

// truncated applies head+tail truncation with an accurate omitted-byte count,
// even when the capture itself already dropped bytes.
func (b *capBuffer) truncated(maxBytes, maxLines int) string {
	if b.dropped == 0 {
		return TruncateHeadTail(string(b.head)+string(b.tail), maxBytes, maxLines)
	}
	headLines := maxLines / 2
	half := max(maxBytes/2, 1)
	h := headPart(b.head, headLines, half)
	t := tailPart(b.tail, maxLines-headLines, half)
	total := int64(len(b.head)) + b.dropped + int64(len(b.tail))
	omitted := total - int64(len(h)) - int64(len(t))
	return fmt.Sprintf("%s\n... [truncated %d bytes]\n%s", h, omitted, t)
}

// headPart returns the first `lines` lines of p, capped to n bytes on a rune boundary.
func headPart(p []byte, lines, n int) string {
	if lines <= 0 {
		return ""
	}
	cut, seen := len(p), 0
	for i, c := range p {
		if c == '\n' {
			if seen++; seen == lines {
				cut = i
				break
			}
		}
	}
	if cut > n {
		cut = n
		for k := 0; k < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(p[cut]); k++ {
			cut--
		}
	}
	return string(p[:cut])
}

// tailPart returns the last `lines` lines of p, capped to n bytes on a rune boundary.
func tailPart(p []byte, lines, n int) string {
	start, seen := 0, 0
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '\n' {
			if seen++; seen == lines {
				start = i + 1
				break
			}
		}
	}
	if len(p)-start > n {
		start = len(p) - n
		for k := 0; k < utf8.UTFMax-1 && start < len(p) && !utf8.RuneStart(p[start]); k++ {
			start++
		}
	}
	return string(p[start:])
}
