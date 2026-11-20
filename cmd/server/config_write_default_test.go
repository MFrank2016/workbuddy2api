package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteDefaultCreatesReadableConfig(t *testing.T) {
	t.Setenv("WB2A_API_KEY", "")
	t.Setenv("WB2A_LISTEN", "")
	path := filepath.Join(t.TempDir(), "nested", "config.json")

	key, err := WriteDefault(path)
	if err != nil {
		t.Fatalf("WriteDefault: %v", err)
	}
	if !strings.HasPrefix(key, "sk-") || len(key) < 16 {
		t.Fatalf("api_key = %q, want sk- prefix and >=16 chars", key)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", st.Mode().Perm())
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.APIKey != key {
		t.Fatalf("api_key = %q, want %q", cfg.APIKey, key)
	}
	if cfg.Listen != "127.0.0.1:7863" {
		t.Fatalf("listen = %q, want 127.0.0.1:7863", cfg.Listen)
	}
}

func TestWriteDefaultRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"keep-me"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := WriteDefault(path); err == nil {
		t.Fatal("WriteDefault overwrote existing config")
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "keep-me") {
		t.Fatalf("existing config changed: %s", b)
	}
}

func TestLoadOrCreateGeneratesThenReuses(t *testing.T) {
	t.Setenv("WB2A_API_KEY", "")
	t.Setenv("WB2A_LISTEN", "")
	path := filepath.Join(t.TempDir(), "config.json")

	cfg, key, err := LoadOrCreate(path)
	if err != nil {
		t.Fatalf("first LoadOrCreate: %v", err)
	}
	if key == "" || cfg.APIKey != key {
		t.Fatalf("generated key = %q, cfg.APIKey = %q", key, cfg.APIKey)
	}

	cfg2, key2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatalf("second LoadOrCreate: %v", err)
	}
	if key2 != "" {
		t.Fatalf("second call regenerated key %q", key2)
	}
	if cfg2.APIKey != key {
		t.Fatalf("api_key changed: %q -> %q", key, cfg2.APIKey)
	}
}

func TestLoadOrCreateFallsBackWhenGenerationFails(t *testing.T) {
	t.Setenv("WB2A_API_KEY", "sk-test-fallback")
	t.Setenv("WB2A_LISTEN", "127.0.0.1:17863")
	old := writeDefault
	writeDefault = func(string) (string, error) { return "", errors.New("read-only fs") }
	t.Cleanup(func() { writeDefault = old })

	cfg, key, err := LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("LoadOrCreate fallback: %v", err)
	}
	if cfg == nil {
		t.Fatal("fallback returned nil config")
	}
	if key != "" {
		t.Fatalf("fallback returned key %q, want empty", key)
	}
	if cfg.APIKey != "sk-test-fallback" {
		t.Fatalf("fallback api_key = %q, want env value", cfg.APIKey)
	}
	if cfg.Listen != "127.0.0.1:17863" {
		t.Fatalf("fallback listen = %q, want env override", cfg.Listen)
	}
}

func TestLoadRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), "目录") {
		t.Fatalf("Load(dir) err = %v, want actionable directory error", err)
	}

	cfg, key, err := LoadOrCreate(dir)
	if err == nil || cfg != nil || key != "" {
		t.Fatalf("LoadOrCreate(dir) = (%v, %q, %v), want error and no generation", cfg, key, err)
	}
}
