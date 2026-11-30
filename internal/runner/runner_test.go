package runner

import (
	"context"
	"strings"
	"testing"
	"time"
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
