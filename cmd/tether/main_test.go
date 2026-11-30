package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"tether/internal/policy"
)

func TestCLIBasicsAndPolicy(t *testing.T) {
	ctx := context.Background()
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI(ctx, pm, []string{"version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("version exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "tether "+Version) {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("help exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "tray") {
		t.Fatalf("help output missing tray subcommand: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"run", "echo", "cli_ok"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("run exit %d: %s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "cli_ok" {
		t.Fatalf("unexpected run output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"run", "sudo", "rm", "-rf", "/"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected policy denial for sudo rm -rf /")
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "type", "abc"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("input dry-run exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected input dry-run output: %q", out.String())
	}
}

func TestCLIInputMoveAbsAndClickAtDryRun(t *testing.T) {
	ctx := context.Background()
	pm, err := policy.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "move-abs", "500", "300", "1920", "1080"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("move-abs exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected move-abs output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "click-at", "500", "300", "1920", "1080", "left"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("click-at exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected click-at output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	seqJSON := `[{"action":"move","dx":5,"dy":5},{"action":"type","text":"hi"}]`
	if code := runCLI(ctx, pm, []string{"input", "--dry-run", "sequence", seqJSON}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("sequence exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dry-run:") {
		t.Fatalf("unexpected sequence output: %q", out.String())
	}
}
