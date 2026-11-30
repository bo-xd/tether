package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestCLIBasics(t *testing.T) {
	ctx := context.Background()

	var out, errBuf bytes.Buffer
	if code := runCLI(ctx, []string{"version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("version exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "ai-control "+Version) {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, []string{"run", "echo", "cli_ok"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("run exit %d: %s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "cli_ok" {
		t.Fatalf("unexpected run output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, []string{"input", "--dry-run", "type", "abc"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("input dry-run exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected input dry-run output: %q", out.String())
	}
}
