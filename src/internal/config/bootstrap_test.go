package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KITE_PROVIDER", "")
	t.Setenv("KITE_MODEL", "")
	t.Setenv("KITE_BASE_URL", "")
	t.Setenv("KITE_WORKDIR", "")
}

func TestDefaultProviderIsOpenAI(t *testing.T) {
	p, ok := DefaultProviders()["openai"]
	if !ok {
		t.Fatal("default provider openai missing")
	}
	if p.APIKeyEnv != "OPENAI_API_KEY" || p.BaseURL != "https://api.openai.com/v1" || DefaultModel != "gpt-4o-mini" {
		t.Fatalf("unexpected defaults: %+v", p)
	}
	if _, legacy := DefaultProviders()["longcat"]; legacy {
		t.Fatal("default providers should not include longcat")
	}
}

func TestBootstrapCreatesTemplateOnce(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	cfg, res, err := Bootstrap("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created {
		t.Fatal("first run should create template")
	}
	if res.Path != filepath.Join(dir, "config", "config.json") {
		t.Fatalf("unexpected path: %s", res.Path)
	}
	if res.Active != "openai" || cfg.Active != "openai" {
		t.Fatalf("active = %q", res.Active)
	}
	if !res.APIKeyMissing {
		t.Fatal("missing API key should be reported")
	}
	raw, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "_comment") || !strings.Contains(string(raw), "OPENAI_API_KEY") {
		t.Fatal("template missing comments or env placeholder")
	}
	if cfg.Providers[cfg.Active].BaseURL != DefaultBaseURL {
		t.Fatal("template provider not parseable")
	}
	// 二次启动不重写。
	_, res2, err := Bootstrap("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Created {
		t.Fatal("second run must not recreate")
	}
	raw2, _ := os.ReadFile(res2.Path)
	if !bytes.Equal(raw, raw2) {
		t.Fatal("second run rewrote existing template")
	}
}

func TestBootstrapReportsPresentKey(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPENAI_API_KEY", "test-key")
	dir := t.TempDir()
	_, res, err := Bootstrap("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.APIKeyMissing {
		t.Fatal("present key incorrectly reported missing")
	}
}

func TestBootstrapKeepsLegacyConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	legacy := filepath.Join(dir, "data", "config.json")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"providers":{"longcat":{"name":"longcat","baseUrl":"https://example.invalid/v1","apiKeyEnv":"LONGCAT_API_KEY","model":"legacy-model"}},"active":"longcat","model":"legacy-model"}`
	if err := os.WriteFile(legacy, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, res, err := Bootstrap("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created {
		t.Fatal("legacy config should not trigger template creation")
	}
	if res.Path != legacy || cfg.Active != "longcat" {
		t.Fatalf("legacy precedence broken: path=%s active=%s", res.Path, cfg.Active)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "config.json")); !os.IsNotExist(err) {
		t.Fatal("primary template should not be created when legacy exists")
	}
}

func TestBootstrapDoesNotOverwriteExistingConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	primary := filepath.Join(dir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(primary), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"providers":{"x":{"name":"x","baseUrl":"https://x.invalid/v1","apiKeyEnv":"X","model":"x"}},"active":"x","model":"x"}`)
	if err := os.WriteFile(primary, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, res, err := Bootstrap("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created {
		t.Fatal("must not overwrite existing config")
	}
	got, _ := os.ReadFile(primary)
	if !bytes.Equal(raw, got) {
		t.Fatal("existing config changed")
	}
}

func TestFirstRunGuideText(t *testing.T) {
	text := FirstRunGuide(BootstrapResult{Path: "/tmp/config/config.json", Active: "openai", Model: "gpt-4o-mini", APIKeyEnv: "OPENAI_API_KEY", APIKeyMissing: true})
	for _, want := range []string{"/tmp/config/config.json", "OPENAI_API_KEY", "export OPENAI_API_KEY", "systemctl restart", "当前无法调用模型"} {
		if !strings.Contains(text, want) {
			t.Fatalf("guide missing %q:\n%s", want, text)
		}
	}
	t.Log(text)
}
