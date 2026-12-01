package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRunEcho(t *testing.T) {
	res, err := Run(context.Background(), Request{
		Command: "echo",
		Args:    []string{"hello", "world"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d", res.ExitCode)
	}
	if strings.TrimSpace(res.Stdout) != "hello world" {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
}

func TestRunShellNonZeroAndStderr(t *testing.T) {
	res, err := Run(context.Background(), Request{
		Command: "echo err_msg >&2; exit 42",
		Shell:   true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 42 {
		t.Fatalf("expected exit 42, got %d", res.ExitCode)
	}
	if strings.TrimSpace(res.Stderr) != "err_msg" {
		t.Fatalf("unexpected stderr: %q", res.Stderr)
	}
}

func TestRunDir(t *testing.T) {
	dir := t.TempDir()
	res, err := Run(context.Background(), Request{
		Command: "pwd",
		Dir:     dir,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != dir {
		t.Fatalf("expected %q, got %q", dir, res.Stdout)
	}
}

func TestRunTimeout(t *testing.T) {
	res, err := Run(context.Background(), Request{
		Command: "sleep 2",
		Shell:   true,
		Timeout: 50 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !res.TimedOut {
		t.Fatal("expected TimedOut=true")
	}
}

func TestTruncateHeadTail(t *testing.T) {
	// Line truncation
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, "line")
	}
	in := strings.Join(lines, "\n")
	out := TruncateHeadTail(in, 4096, 6)
	if !strings.Contains(out, "... [truncated ") {
		t.Fatalf("expected line truncation marker, got %q", out)
	}

	// Byte truncation via Run
	res, err := Run(context.Background(), Request{
		Command:  "printf 'A%.0s' {1..200}",
		Shell:    true,
		MaxBytes: 40,
		MaxLines: 100,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !strings.Contains(res.Stdout, "... [truncated 160 bytes]") {
		t.Fatalf("expected byte truncation marker, got %q", res.Stdout)
	}

	// FullOutput bypasses truncation
	full, err := Run(context.Background(), Request{
		Command:    "printf 'B%.0s' {1..200}",
		Shell:      true,
		MaxBytes:   40,
		FullOutput: true,
	})
	if err != nil {
		t.Fatalf("Run FullOutput failed: %v", err)
	}
	if strings.Contains(full.Stdout, "truncated") || len(full.Stdout) != 200 {
		t.Fatalf("expected full 200 bytes, got len=%d", len(full.Stdout))
	}
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	start := time.Now()
	res, err := Run(context.Background(), Request{
		Command: "sleep 5; true",
		Shell:   true,
		Timeout: 50 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if !res.TimedOut {
		t.Fatal("expected TimedOut=true")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Run took too long to kill process group: %v", time.Since(start))
	}
}

func TestRunContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	res, err := Run(ctx, Request{
		Command: "sleep 5; true",
		Shell:   true,
		Timeout: 5 * time.Second,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if res.TimedOut {
		t.Fatal("expected TimedOut=false on parent cancel")
	}
}

func TestTruncateHeadTailUTF8Safe(t *testing.T) {
	in := "aaa" + strings.Repeat("é", 10) + "bbb"
	out := TruncateHeadTail(in, 8, 100)
	if !utf8.ValidString(out) {
		t.Fatalf("TruncateHeadTail produced invalid UTF-8: %q", out)
	}
	if !strings.HasPrefix(out, "aaa") || !strings.HasSuffix(out, "bbb") {
		t.Fatalf("unexpected truncated output: %q", out)
	}
}

func TestRunEmptyCommand(t *testing.T) {
	res, err := Run(context.Background(), Request{})
	if err == nil {
		t.Fatal("expected error for empty command")
	}
	if res.ExitCode != -1 {
		t.Fatalf("expected ExitCode -1, got %d", res.ExitCode)
	}
}

func TestRunShellWithArgs(t *testing.T) {
	res, err := Run(context.Background(), Request{
		Command: "echo",
		Args:    []string{"hello_shell_args"},
		Shell:   true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "hello_shell_args" {
		t.Fatalf("expected hello_shell_args, got %q", res.Stdout)
	}
}

func TestRunBackgroundChildWaitDelay(t *testing.T) {
	// A command that spawns a background child holding stdout open should
	// return exit code 0 without error once WaitDelay expires.
	res, err := Run(context.Background(), Request{
		Command: "sleep 2 & echo bg_ok",
		Shell:   true,
		Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected nil error on ErrWaitDelay with exit 0, got %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected ExitCode 0, got %d", res.ExitCode)
	}
	if !strings.Contains(res.Stdout, "bg_ok") {
		t.Fatalf("expected bg_ok in stdout, got %q", res.Stdout)
	}
}

func TestCapBufferBoundedCapture(t *testing.T) {
	b := &capBuffer{limit: 16}
	for i := 0; i < 10; i++ {
		_, _ = b.Write([]byte("0123456789\n"))
	}
	if b.dropped == 0 {
		t.Fatal("expected dropped > 0")
	}
	full := b.String()
	if !strings.Contains(full, "... [truncated ") {
		t.Fatalf("expected truncation marker in String(), got %q", full)
	}
	trunc := b.truncated(12, 4)
	if !strings.Contains(trunc, "... [truncated ") {
		t.Fatalf("expected truncation marker in truncated(), got %q", trunc)
	}
	if !strings.HasPrefix(trunc, "01234") || !strings.HasSuffix(trunc, "56789\n") {
		t.Fatalf("unexpected head/tail in truncated(): %q", trunc)
	}
}
