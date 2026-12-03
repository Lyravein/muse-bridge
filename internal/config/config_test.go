package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad_GeneratesAndPersistsKeys(t *testing.T) {
	dir := t.TempDir()

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}
	if len(cfg.APIKey) < 4 || cfg.APIKey[:4] != "m2a_" {
		t.Errorf("APIKey = %q, want prefix m2a_", cfg.APIKey)
	}
	if len(cfg.AdminKey) < 8 || cfg.AdminKey[:8] != "m2a_adm_" {
		t.Errorf("AdminKey = %q, want prefix m2a_adm_", cfg.AdminKey)
	}
	if cfg.Host != "127.0.0.1" {
		t.Errorf("Host = %q, want 127.0.0.1", cfg.Host)
	}
	if cfg.Port != 18610 {
		t.Errorf("Port = %d, want 18610", cfg.Port)
	}
	if cfg.MediaRetentionDays != 7 {
		t.Errorf("MediaRetentionDays = %d, want 7", cfg.MediaRetentionDays)
	}

	reloaded, err := Load(dir)
	if err != nil {
		t.Fatalf("reload Load: %v", err)
	}
	if reloaded.APIKey != cfg.APIKey || reloaded.AdminKey != cfg.AdminKey {
		t.Errorf("keys not persisted: first %q/%q, reload %q/%q",
			cfg.APIKey, cfg.AdminKey, reloaded.APIKey, reloaded.AdminKey)
	}

	info, err := os.Stat(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("config.json missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config.json mode = %o, want 600", perm)
	}
}

func TestLoad_RejectsNonLoopbackWithoutTLS(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE_HOST", "0.0.0.0")
	t.Setenv("MUSE_TLS_CERT", "")
	t.Setenv("MUSE_TLS_KEY", "")

	_, err := Load(dir)
	if err == nil {
		t.Fatal("Load with non-loopback host and no TLS must fail, got nil error")
	}
	errMsg := ""
	if err != nil {
		errMsg = strings.ToLower(err.Error())
	}
	if !strings.Contains(errMsg, "tls") {
		t.Errorf("error %v should mention TLS requirement", err)
	}
}

func TestLoad_AllowsNonLoopbackWithTLS(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE_HOST", "0.0.0.0")
	t.Setenv("MUSE_TLS_CERT", "/tmp/cert.pem")
	t.Setenv("MUSE_TLS_KEY", "/tmp/key.pem")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load with TLS: %v", err)
	}
	if cfg.Host != "0.0.0.0" {
		t.Errorf("Host = %q, want 0.0.0.0", cfg.Host)
	}
	if cfg.TLSCertFile != "/tmp/cert.pem" || cfg.TLSKeyFile != "/tmp/key.pem" {
		t.Errorf("TLS files not applied: %q / %q", cfg.TLSCertFile, cfg.TLSKeyFile)
	}
}

func TestLoad_EnvOverridesPersistedAndDotEnv(t *testing.T) {
	dir := t.TempDir()

	dotEnv := "MUSE_PORT=19555\nMUSE_PUBLIC_BASE=http://dotenv.example\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(dotEnv), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	t.Setenv("MUSE_PORT", "19000")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != 19000 {
		t.Errorf("Port = %d, want 19000 (env must win over .env and config.json)", cfg.Port)
	}
	if cfg.PublicBase != "http://dotenv.example" {
		t.Errorf("PublicBase = %q, want value from .env", cfg.PublicBase)
	}
}

func TestResolveModel_ChatCodeAndImageModes(t *testing.T) {
	cases := []struct {
		name string
		mode Mode
	}{
		{"muse-code", ModeCode},
		{"claude-sonnet-4", ModeCode},
		{"gpt-5", ModeCode},
		{"muse-chat", ModeChat},
		{"gpt-4o", ModeChat},
		{"totally-unknown-model", ModeChat},
		{"muse-image", ModeImage},
		{"dall-e-3", ModeImage},
	}
	for _, tc := range cases {
		got := ResolveModel(tc.name)
		if got.Mode != tc.mode {
			t.Errorf("ResolveModel(%q).Mode = %q, want %q", tc.name, got.Mode, tc.mode)
		}
		if got.ID == "" {
			t.Errorf("ResolveModel(%q) returned empty ID", tc.name)
		}
	}

	models := AllModels()
	if len(models) == 0 {
		t.Error("AllModels() returned no models")
	}
}
