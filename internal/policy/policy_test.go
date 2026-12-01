package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadOrCreateAndHotReload(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if !m.Config().AllowExec || m.Config().MaxOutputBytes != 4096 {
		t.Fatalf("unexpected default config: %+v", m.Config())
	}

	changed, err := m.ReloadIfChanged()
	if err != nil || changed {
		t.Fatalf("expected no change on immediate ReloadIfChanged, got changed=%v err=%v", changed, err)
	}

	// Update file on disk with a new mtime
	time.Sleep(15 * time.Millisecond)
	cfg := m.Config()
	cfg.Paused = true
	data, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatalf("write updated config: %v", err)
	}

	changed, err = m.ReloadIfChanged()
	if err != nil || !changed {
		t.Fatalf("expected ReloadIfChanged=true, got changed=%v err=%v", changed, err)
	}
	if !m.Config().Paused {
		t.Fatal("expected Paused=true after reload")
	}
}

func TestEnforcementAndAuditRingBuffer(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	if err := m.CheckExec("echo hello", ""); err != nil {
		t.Fatalf("expected echo allowed, got %v", err)
	}
	if err := m.CheckExec("sudo rm -rf /", ""); err == nil {
		t.Fatal("expected sudo rm -rf blocked")
	}
	if err := m.CheckExec("cat ~/.ssh/id_rsa", ""); err == nil {
		t.Fatal("expected ~/.ssh blocked")
	}
	if err := m.CheckCDP("navigate", "https://mybank.example.com", true); err == nil {
		t.Fatal("expected bank URL blocked")
	}
	if err := m.CheckCDP("navigate", "https://example.com", true); err != nil {
		t.Fatalf("expected example.com allowed, got %v", err)
	}

	if err := m.Update(func(c *Config) { c.ReadOnly = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := m.CheckHypr("workspaces", false); err != nil {
		t.Fatalf("expected read-only hypr query allowed, got %v", err)
	}
	if err := m.CheckHypr("dispatch workspace 2", true); err == nil {
		t.Fatal("expected read-only hypr dispatch blocked")
	}
	if err := m.CheckUinput("type"); err == nil {
		t.Fatal("expected read-only uinput blocked")
	}

	entries := m.RecentAudit(5)
	if len(entries) != 5 {
		t.Fatalf("expected 5 audit entries, got %d", len(entries))
	}
	if entries[len(entries)-1].Allowed || !strings.Contains(entries[len(entries)-1].Reason, "read-only") {
		t.Fatalf("unexpected last audit entry: %+v", entries[len(entries)-1])
	}
}

func TestFilterClients(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	raw := json.RawMessage(`[
		{"address":"0x1","class":"kitty","title":"nvim"},
		{"address":"0x2","class":"1Password","title":"Vault"},
		{"address":"0x3","class":"firefox","title":"My Bank Login"}
	]`)
	filtered, err := m.FilterClients(raw)
	if err != nil {
		t.Fatalf("FilterClients: %v", err)
	}
	s := string(filtered)
	if !strings.Contains(s, "kitty") || strings.Contains(s, "1Password") || strings.Contains(s, "Bank") {
		t.Fatalf("unexpected filtered clients: %s", s)
	}
}

func TestCheckScreenAndClipboard(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}

	if err := m.Update(func(c *Config) { c.ReadOnly = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := m.CheckScreen("kitty", "nvim"); err != nil {
		t.Fatalf("expected CheckScreen allowed in read_only, got %v", err)
	}
	if err := m.CheckScreen("1Password", "Vault"); err == nil {
		t.Fatal("expected CheckScreen blocked for denied window")
	}
	if err := m.CheckClipboard("get", false, "kitty", "nvim"); err != nil {
		t.Fatalf("expected clipboard get allowed in read_only, got %v", err)
	}
	if err := m.CheckClipboard("set", true, "kitty", "nvim"); err == nil {
		t.Fatal("expected clipboard set blocked in read_only")
	}

	if err := m.Update(func(c *Config) { c.AllowScreen = false }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := m.CheckScreen("kitty", "nvim"); err == nil {
		t.Fatal("expected CheckScreen blocked when allow_screen=false")
	}
}

func TestCheckCDPAllowDomains(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := m.Update(func(c *Config) {
		c.CDPAllowDomains = []string{"example.com", "*.trusted.org"}
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if err := m.CheckCDP("navigate", "https://example.com/page", true); err != nil {
		t.Fatalf("expected exact allowed domain permitted, got %v", err)
	}
	if err := m.CheckCDP("navigate", "https://sub.example.com:8443/app", true); err != nil {
		t.Fatalf("expected subdomain of allowed domain permitted, got %v", err)
	}
	if err := m.CheckCDP("navigate", "https://api.trusted.org/v1", true); err != nil {
		t.Fatalf("expected wildcard allowed domain permitted, got %v", err)
	}
	if err := m.CheckCDP("navigate", "https://notexample.com/", true); err == nil {
		t.Fatal("expected suffix-spoofed domain denied")
	}
	if err := m.CheckCDP("navigate", "https://evil.com/example.com", true); err == nil {
		t.Fatal("expected unallowed domain denied")
	}
	if err := m.CheckCDP("navigate", "https://bank.example.com/", true); err == nil {
		t.Fatal("expected deny pattern to override allow domain")
	}
}

func TestConcurrentAndInputSpeedDefaults(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"paused":false}`), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	mgr, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	cfg := mgr.Config()
	if !cfg.AllowConcurrent {
		t.Fatalf("expected AllowConcurrent to default to true on legacy config")
	}
	if cfg.InputSpeed != 1.0 {
		t.Fatalf("expected InputSpeed=1.0, got %v", cfg.InputSpeed)
	}
	if err := mgr.Update(func(c *Config) { c.InputSpeed = 50 }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := mgr.Config().InputSpeed; got != 10.0 {
		t.Fatalf("expected InputSpeed clamped to 10.0, got %v", got)
	}
}

func TestMultiWildcardPatternAcrossSlash(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	m, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := m.Update(func(c *Config) {
		c.CDPDenyPatterns = append(c.CDPDenyPatterns, "https://*.internal/*admin*")
		c.WindowDenyPatterns = append(c.WindowDenyPatterns, "*vault*/*")
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if err := m.CheckCDP("navigate", "https://portal.internal/v1/admin/users", true); err == nil {
		t.Fatal("expected multi-wildcard CDP pattern with slashes to deny")
	}
	if err := m.CheckCDP("navigate", "chrome://settings/passwords", true); err == nil {
		t.Fatal("expected chrome://settings/passwords to be denied")
	}
	if !m.IsWindowDenied("app", "My Vault / Secrets") {
		t.Fatal("expected multi-wildcard window pattern with slash to deny")
	}
	if err := m.CheckExec("cat /tmp/.env.local", ""); err == nil {
		t.Fatal("expected .env* path pattern to deny command referencing /tmp/.env.local")
	}
}
