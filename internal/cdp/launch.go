package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var defaultBrowserCandidates = []string{
	"helium-browser",
	"google-chrome",
	"chromium",
	"chromium-browser",
	"brave",
	"brave-browser",
	"vivaldi",
	"microsoft-edge",
}

// LaunchOptions configures launching a CDP-enabled Chromium browser.
type LaunchOptions struct {
	Port        int    `json:"port,omitempty"`
	Binary      string `json:"binary,omitempty"`
	UserDataDir string `json:"user_data_dir,omitempty"`
	URL         string `json:"url,omitempty"`
	Headless    bool   `json:"headless,omitempty"`
}

// LaunchResult describes the running CDP browser endpoint.
type LaunchResult struct {
	AlreadyRunning bool            `json:"already_running"`
	Port           int             `json:"port"`
	BaseURL        string          `json:"base_url"`
	Binary         string          `json:"binary,omitempty"`
	UserDataDir    string          `json:"user_data_dir,omitempty"`
	PID            int             `json:"pid,omitempty"`
	Version        json.RawMessage `json:"version,omitempty"`
}

// FindBrowser returns the first available Chromium-based browser executable.
func FindBrowser(preferred string) (string, error) {
	if p := strings.TrimSpace(preferred); p != "" {
		if path, err := exec.LookPath(p); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("cdp: browser %q not found in PATH", preferred)
	}
	for _, cand := range defaultBrowserCandidates {
		if path, err := exec.LookPath(cand); err == nil {
			return path, nil
		}
	}
	return "", errors.New("cdp: no Chromium-based browser found in PATH (tried helium-browser, google-chrome, chromium, brave)")
}

// LaunchBrowser ensures a Chromium-based browser is listening on 127.0.0.1:<port>
// with --remote-debugging-port enabled, using an isolated user-data-dir by default
// so it does not collide with the user's primary browser session.
func LaunchBrowser(ctx context.Context, opts LaunchOptions) (LaunchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	port := opts.Port
	if port <= 0 {
		port = 9222
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	if ver, err := VersionInfo(ctx, baseURL); err == nil {
		return LaunchResult{
			AlreadyRunning: true,
			Port:           port,
			BaseURL:        baseURL,
			Version:        ver,
		}, nil
	}

	binPath, err := FindBrowser(opts.Binary)
	if err != nil {
		return LaunchResult{}, err
	}

	dataDir := strings.TrimSpace(opts.UserDataDir)
	if dataDir == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil || cfgDir == "" {
			cfgDir = os.TempDir()
		}
		dataDir = filepath.Join(cfgDir, "tether", fmt.Sprintf("cdp-profile-%d", port))
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return LaunchResult{}, fmt.Errorf("cdp: mkdir user-data-dir: %w", err)
	}

	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + dataDir,
		"--no-first-run",
		"--no-default-browser-check",
	}
	if opts.Headless {
		args = append(args, "--headless=new")
	}
	if u := strings.TrimSpace(opts.URL); u != "" {
		args = append(args, u)
	} else {
		args = append(args, "about:blank")
	}

	cmd := exec.Command(binPath, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		return LaunchResult{}, fmt.Errorf("cdp: start %s: %w", binPath, err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return LaunchResult{}, err
		}
		if ver, err := VersionInfo(ctx, baseURL); err == nil {
			return LaunchResult{
				AlreadyRunning: false,
				Port:           port,
				BaseURL:        baseURL,
				Binary:         binPath,
				UserDataDir:    dataDir,
				PID:            pid,
				Version:        ver,
			}, nil
		}
		select {
		case <-ctx.Done():
			return LaunchResult{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}

	return LaunchResult{}, fmt.Errorf("cdp: %s started (pid %d) but %s did not respond within 8s", binPath, pid, baseURL)
}
