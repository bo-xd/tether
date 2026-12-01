package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Config holds the persistent security, permission, and output policy for tether.
type Config struct {
	Paused             bool     `json:"paused"`
	ReadOnly           bool     `json:"read_only"`
	AllowExec          bool     `json:"allow_exec"`
	AllowHypr          bool     `json:"allow_hypr"`
	AllowUinput        bool     `json:"allow_uinput"`
	AllowCDP           bool     `json:"allow_cdp"`
	AllowScreen        bool     `json:"allow_screen"`
	AllowConcurrent    bool     `json:"allow_concurrent"`
	InputSpeed         float64  `json:"input_speed,omitempty"`
	ExecDenyPatterns   []string `json:"exec_deny_patterns"`
	PathDenyPatterns   []string `json:"path_deny_patterns"`
	WindowDenyPatterns []string `json:"window_deny_patterns"`
	CDPAllowDomains    []string `json:"cdp_allow_domains,omitempty"`
	CDPDenyPatterns    []string `json:"cdp_deny_patterns"`
	MaxOutputBytes     int      `json:"max_output_bytes"`
	MaxOutputLines     int      `json:"max_output_lines"`
	AuditCapacity      int      `json:"audit_capacity"`
}

// DefaultConfig returns sane default policy settings.
func DefaultConfig() Config {
	return Config{
		Paused:          false,
		ReadOnly:        false,
		AllowExec:       true,
		AllowHypr:       true,
		AllowUinput:     true,
		AllowCDP:        true,
		AllowScreen:     true,
		AllowConcurrent: true,
		InputSpeed:      1.0,
		ExecDenyPatterns: []string{
			"rm -rf",
			"sudo",
			"dd ",
			"mkfs",
			"shutdown",
			"reboot",
			"poweroff",
			":(){ :|:& };:",
		},
		PathDenyPatterns: []string{
			"~/.ssh",
			"~/.gnupg",
			"*.env",
			".env*",
			"*.key",
			"*.pem",
		},
		WindowDenyPatterns: []string{
			"*1password*",
			"*bitwarden*",
			"*keepass*",
			"*passbolt*",
			"*bank*",
			"*paypal*",
			"*authenticator*",
		},
		CDPDenyPatterns: []string{
			"chrome://settings*",
			"chrome://password*",
			"*bank*",
			"*paypal*",
			"*password*",
		},
		MaxOutputBytes: 4096,
		MaxOutputLines: 100,
		AuditCapacity:  100,
	}
}

// DefaultConfigPath returns ~/.config/tether/config.json.
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("policy: user home dir: %w", err)
	}
	return filepath.Join(home, ".config", "tether", "config.json"), nil
}

// AuditEntry records a single policy decision or tool invocation.
type AuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Tool      string    `json:"tool"`
	Action    string    `json:"action"`
	Allowed   bool      `json:"allowed"`
	Reason    string    `json:"reason,omitempty"`
}

// Manager manages policy loading, hot-reloading, enforcement, and audit logging.
type Manager struct {
	mu      sync.RWMutex
	path    string
	cfg     Config
	modTime time.Time

	auditMu  sync.Mutex
	auditBuf []AuditEntry
	auditPos int
	auditLen int
}

// LoadOrCreate loads the config from path, creating it with defaults if missing.
func LoadOrCreate(path string) (*Manager, error) {
	if path == "" {
		var err error
		path, err = DefaultConfigPath()
		if err != nil {
			return nil, err
		}
	}

	m := &Manager{
		path: path,
		cfg:  DefaultConfig(),
	}

	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := m.saveLocked(); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, fmt.Errorf("policy: stat %s: %w", path, err)
	}

	if err := m.Reload(); err != nil {
		return nil, err
	}
	return m, nil
}

// Path returns the config file path.
func (m *Manager) Path() string {
	return m.path
}

// Config returns a snapshot of the current configuration.
func (m *Manager) Config() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// Update mutates the config atomically and persists it to disk.
func (m *Manager) Update(fn func(*Config)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(&m.cfg)
	m.applyDefaultsLocked()
	return m.saveLocked()
}

func (m *Manager) applyDefaultsLocked() {
	if m.cfg.MaxOutputBytes <= 0 {
		m.cfg.MaxOutputBytes = 4096
	}
	if m.cfg.MaxOutputLines <= 0 {
		m.cfg.MaxOutputLines = 100
	}
	if m.cfg.AuditCapacity <= 0 {
		m.cfg.AuditCapacity = 100
	}
	if m.cfg.InputSpeed <= 0 {
		m.cfg.InputSpeed = 1.0
	} else if m.cfg.InputSpeed < 0.25 {
		m.cfg.InputSpeed = 0.25
	} else if m.cfg.InputSpeed > 10.0 {
		m.cfg.InputSpeed = 10.0
	}
}

func (m *Manager) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return fmt.Errorf("policy: mkdir %s: %w", filepath.Dir(m.path), err)
	}
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("policy: marshal config: %w", err)
	}
	data = append(data, '\n')
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("policy: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, m.path); err != nil {
		return fmt.Errorf("policy: rename %s: %w", m.path, err)
	}
	if info, err := os.Stat(m.path); err == nil {
		m.modTime = info.ModTime()
	}
	return nil
}

// Reload reads the config file from disk and updates the in-memory policy.
func (m *Manager) Reload() error {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return fmt.Errorf("policy: read %s: %w", m.path, err)
	}
	info, err := os.Stat(m.path)
	if err != nil {
		return fmt.Errorf("policy: stat %s: %w", m.path, err)
	}

	cfg := DefaultConfig()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("policy: parse %s: %w", m.path, err)
	}

	m.mu.Lock()
	m.cfg = cfg
	m.applyDefaultsLocked()
	m.modTime = info.ModTime()
	capAudit := m.cfg.AuditCapacity
	m.mu.Unlock()

	m.auditMu.Lock()
	if len(m.auditBuf) != capAudit {
		m.auditBuf = make([]AuditEntry, capAudit)
		m.auditPos = 0
		m.auditLen = 0
	}
	m.auditMu.Unlock()
	return nil
}

// ReloadIfChanged reloads the config file if its mtime has changed.
func (m *Manager) ReloadIfChanged() (bool, error) {
	info, err := os.Stat(m.path)
	if err != nil {
		return false, fmt.Errorf("policy: stat %s: %w", m.path, err)
	}
	m.mu.RLock()
	prev := m.modTime
	m.mu.RUnlock()
	if !info.ModTime().Equal(prev) {
		if err := m.Reload(); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// StartSIGHUPHandler listens for SIGHUP and reloads the config until stopCh is closed.
func (m *Manager) StartSIGHUPHandler(stopCh <-chan struct{}) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-stopCh:
				return
			case <-ch:
				_ = m.Reload()
			}
		}
	}()
}

// RecordAudit appends an audit entry into the thread-safe ring buffer.
func (m *Manager) RecordAudit(tool, action string, allowed bool, reason string) {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	if len(m.auditBuf) == 0 {
		m.auditBuf = make([]AuditEntry, 100)
	}
	m.auditBuf[m.auditPos] = AuditEntry{
		Timestamp: time.Now().UTC(),
		Tool:      tool,
		Action:    action,
		Allowed:   allowed,
		Reason:    reason,
	}
	m.auditPos = (m.auditPos + 1) % len(m.auditBuf)
	if m.auditLen < len(m.auditBuf) {
		m.auditLen++
	}
}

// RecentAudit returns up to n most recent audit entries in chronological order (oldest first).
func (m *Manager) RecentAudit(n int) []AuditEntry {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	if m.auditLen == 0 || n == 0 {
		return nil
	}
	if n < 0 || n > m.auditLen {
		n = m.auditLen
	}
	out := make([]AuditEntry, 0, n)
	start := (m.auditPos - n + len(m.auditBuf)) % len(m.auditBuf)
	for i := 0; i < n; i++ {
		idx := (start + i) % len(m.auditBuf)
		out = append(out, m.auditBuf[idx])
	}
	return out
}

// CheckExec verifies whether a command and optional working directory are permitted.
func (m *Manager) CheckExec(cmdLine, dir string) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("exec", cmdLine, "tether is paused")
	}
	if !cfg.AllowExec {
		return m.deny("exec", cmdLine, "exec is disabled by policy")
	}
	if cfg.ReadOnly {
		return m.deny("exec", cmdLine, "read-only mode blocks exec")
	}

	lowerCmd := strings.ToLower(cmdLine)
	for _, pat := range cfg.ExecDenyPatterns {
		if pat == "" {
			continue
		}
		if matchPattern(lowerCmd, strings.ToLower(pat)) {
			return m.deny("exec", cmdLine, fmt.Sprintf("command matches deny pattern %q", pat))
		}
	}

	for _, pat := range cfg.PathDenyPatterns {
		if pat == "" {
			continue
		}
		expanded := expandTilde(pat)
		if dir != "" && matchPath(dir, expanded) {
			return m.deny("exec", cmdLine, fmt.Sprintf("dir matches denied path %q", pat))
		}
		if matchPattern(lowerCmd, strings.ToLower(pat)) || (expanded != pat && matchPattern(lowerCmd, strings.ToLower(expanded))) {
			return m.deny("exec", cmdLine, fmt.Sprintf("command references denied path %q", pat))
		}
	}

	m.RecordAudit("exec", cmdLine, true, "")
	return nil
}

// CheckHypr verifies whether a Hyprland read or mutating dispatch action is permitted.
func (m *Manager) CheckHypr(action string, isMutation bool) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("hypr", action, "tether is paused")
	}
	if !cfg.AllowHypr {
		return m.deny("hypr", action, "hypr is disabled by policy")
	}
	if isMutation && cfg.ReadOnly {
		return m.deny("hypr", action, "read-only mode blocks hypr dispatch")
	}
	m.RecordAudit("hypr", action, true, "")
	return nil
}

// CheckUinput verifies whether virtual keyboard/mouse input is permitted.
func (m *Manager) CheckUinput(action string) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("uinput", action, "tether is paused")
	}
	if !cfg.AllowUinput {
		return m.deny("uinput", action, "uinput is disabled by policy")
	}
	if cfg.ReadOnly {
		return m.deny("uinput", action, "read-only mode blocks uinput")
	}
	m.RecordAudit("uinput", action, true, "")
	return nil
}

// CheckCDP verifies whether a CDP action (and optional target URL) is permitted.
func (m *Manager) CheckCDP(action, targetURL string, isMutation bool) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("cdp", action, "tether is paused")
	}
	if !cfg.AllowCDP {
		return m.deny("cdp", action, "cdp is disabled by policy")
	}
	if isMutation && cfg.ReadOnly {
		return m.deny("cdp", action, "read-only mode blocks mutating cdp action")
	}
	if targetURL != "" {
		lowerURL := strings.ToLower(targetURL)
		for _, pat := range cfg.CDPDenyPatterns {
			if pat != "" && matchPattern(lowerURL, strings.ToLower(pat)) {
				return m.deny("cdp", action+" "+targetURL, fmt.Sprintf("URL matches deny pattern %q", pat))
			}
		}
		if len(cfg.CDPAllowDomains) > 0 && !matchAllowedDomain(targetURL, cfg.CDPAllowDomains) {
			return m.deny("cdp", action+" "+targetURL, "URL domain is not in cdp_allow_domains")
		}
	}
	m.RecordAudit("cdp", action, true, "")
	return nil
}

// CheckScreen verifies whether screen capture is permitted (allowed in read_only,
// blocked when paused, allow_screen=false, or active window is denied).
func (m *Manager) CheckScreen(activeClass, activeTitle string) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("screen", "capture", "tether is paused")
	}
	if !cfg.AllowScreen {
		return m.deny("screen", "capture", "screen capture is disabled by policy")
	}
	if m.IsWindowDenied(activeClass, activeTitle) {
		return m.deny("screen", "capture", fmt.Sprintf("active window %q is restricted", activeClass))
	}
	m.RecordAudit("screen", "capture", true, "")
	return nil
}

// CheckClipboard verifies whether clipboard read/write is permitted.
func (m *Manager) CheckClipboard(action string, isWrite bool, activeClass, activeTitle string) error {
	cfg := m.Config()
	if cfg.Paused {
		return m.deny("clipboard", action, "tether is paused")
	}
	if isWrite && cfg.ReadOnly {
		return m.deny("clipboard", action, "read-only mode blocks clipboard write")
	}
	if m.IsWindowDenied(activeClass, activeTitle) {
		return m.deny("clipboard", action, fmt.Sprintf("active window %q is restricted", activeClass))
	}
	m.RecordAudit("clipboard", action, true, "")
	return nil
}

// IsWindowDenied returns true if a window class or title matches window_deny_patterns.
func (m *Manager) IsWindowDenied(class, title string) bool {
	cfg := m.Config()
	lc := strings.ToLower(class)
	lt := strings.ToLower(title)
	for _, pat := range cfg.WindowDenyPatterns {
		if pat == "" {
			continue
		}
		lp := strings.ToLower(pat)
		if matchPattern(lc, lp) || matchPattern(lt, lp) {
			return true
		}
	}
	return false
}

// FilterClients redacts/omits windows from raw `j/clients` JSON that match window_deny_patterns.
func (m *Manager) FilterClients(rawJSON json.RawMessage) (json.RawMessage, error) {
	var clients []map[string]any
	if err := json.Unmarshal(rawJSON, &clients); err != nil {
		return nil, fmt.Errorf("policy: parse hypr clients: %w", err)
	}
	filtered := make([]map[string]any, 0, len(clients))
	for _, cl := range clients {
		class, _ := cl["class"].(string)
		title, _ := cl["title"].(string)
		if m.IsWindowDenied(class, title) {
			continue
		}
		filtered = append(filtered, cl)
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *Manager) deny(tool, action, reason string) error {
	m.RecordAudit(tool, action, false, reason)
	return fmt.Errorf("policy denied (%s): %s", tool, reason)
}

func expandTilde(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func matchPath(target, pattern string) bool {
	cleanTarget := filepath.Clean(target)
	cleanPat := filepath.Clean(pattern)
	if cleanTarget == cleanPat || strings.HasPrefix(cleanTarget, cleanPat+string(filepath.Separator)) {
		return true
	}
	base := filepath.Base(cleanTarget)
	if ok, _ := filepath.Match(cleanPat, base); ok {
		return true
	}
	if ok, _ := filepath.Match(cleanPat, cleanTarget); ok {
		return true
	}
	return false
}

// matchPattern supports `*`/`?` wildcards (matching across `/`) or substring match when no wildcard is present.
func matchPattern(s, pat string) bool {
	if strings.ContainsAny(pat, "*?") {
		if globMatch(pat, s) {
			return true
		}
		// Also check trimmed wildcard as substring for patterns like ".env*" against "cat /tmp/.env.local".
		trimmed := strings.Trim(pat, "*?")
		if trimmed != "" && !strings.ContainsAny(trimmed, "*?") {
			return strings.Contains(s, trimmed)
		}
		return false
	}
	return strings.Contains(s, pat)
}

// globMatch matches s against pat where '*' matches any sequence of bytes
// (including '/') and '?' matches any single byte.
func globMatch(pat, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pat) && (pat[pi] == '?' || pat[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(pat) && pat[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

func matchAllowedDomain(rawURL string, allowDomains []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, dom := range allowDomains {
		ld := strings.ToLower(strings.TrimSpace(dom))
		if ld == "" {
			continue
		}
		if strings.ContainsAny(ld, "*?") {
			if ok, _ := filepath.Match(ld, host); ok {
				return true
			}
			continue
		}
		if host == ld || strings.HasSuffix(host, "."+ld) {
			return true
		}
	}
	return false
}
