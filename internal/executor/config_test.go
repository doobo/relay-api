package executor

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "executor.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadSharesTopLevelModelWithCodex(t *testing.T) {
	t.Setenv("RELAY_MODEL", "")
	t.Setenv("OPENCODE_MODEL", "")
	t.Setenv("CODEX_MODEL", "")
	cfg, err := Load(writeConfig(t, `{
		"adapter": "codex",
		"model": "gpt-6-luna"
	}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Codex.Model != "gpt-6-luna" {
		t.Fatalf("codex model = %q, want gpt-6-luna", cfg.Codex.Model)
	}
	if got := cfg.AdapterModel(); got != "gpt-6-luna" {
		t.Fatalf("adapter model = %q, want gpt-6-luna", got)
	}
}

func TestLoadExplicitCodexModelWins(t *testing.T) {
	t.Setenv("RELAY_MODEL", "")
	t.Setenv("CODEX_MODEL", "")
	cfg, err := Load(writeConfig(t, `{
		"adapter": "codex",
		"model": "relay_proxy/deepseek-v4.1-flash-new",
		"codex": {"model": "gpt-6-luna"}
	}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Codex.Model != "gpt-6-luna" {
		t.Fatalf("codex model = %q, want gpt-6-luna", cfg.Codex.Model)
	}
	if cfg.Opencode.Model != "relay_proxy/deepseek-v4.1-flash-new" {
		t.Fatalf("opencode model = %q", cfg.Opencode.Model)
	}
}

func TestLoadOpencodeModelUnchanged(t *testing.T) {
	t.Setenv("RELAY_MODEL", "")
	t.Setenv("OPENCODE_MODEL", "")
	cfg, err := Load(writeConfig(t, `{"adapter": "opencode", "model": "relay_proxy/deepseek-v4.1-flash-new"}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.AdapterModel(); got != "relay_proxy/deepseek-v4.1-flash-new" {
		t.Fatalf("adapter model = %q", got)
	}
}
