// Package config provides layered configuration for muse-bridge.
//
// Precedence (highest wins): process environment variables, then a .env file
// colocated with the data directory, then values persisted in
// data/config.json, then built-in defaults. API and admin keys are generated
// with crypto/rand on first start and persisted with mode 0600.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
) // Mode selects gateway behavior for a model name.
type Mode string

const (
	ModeChat  Mode = "chat"
	ModeCode  Mode = "code"
	ModeImage Mode = "image"
)

// ModelSpec maps a public OpenAI-style model name to a gateway mode.
type ModelSpec struct {
	ID          string
	Mode        Mode
	Description string
}

// Config is the resolved gateway configuration.
type Config struct {
	Host               string
	Port               int
	TLSCertFile        string
	TLSKeyFile         string
	DataDir            string
	PublicBase         string
	APIKey             string
	AdminKey           string
	KeepaliveInterval  time.Duration
	PollInterval       time.Duration
	ChatTimeout        time.Duration
	ImageTimeout       time.Duration
	SessionIdleTTL     time.Duration
	MaxThreadTurns     int
	MediaRetentionDays int
	MaxLogEntries      int
	AutoApproveEgress  bool
	KeysGenerated      bool
}

type persistedConfig struct {
	APIKey   string `json:"api_key,omitempty"`
	AdminKey string `json:"admin_key,omitempty"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
}

// Defaults for durations and limits.
const (
	DefaultKeepaliveInterval = 15 * time.Minute
	DefaultPollInterval      = 1200 * time.Millisecond
	DefaultChatTimeout       = 10 * time.Minute
	DefaultImageTimeout      = 5 * time.Minute
	DefaultSessionIdleTTL    = 24 * time.Hour
	DefaultMaxThreadTurns    = 30
	DefaultMediaRetention    = 7
	DefaultMaxLogEntries     = 500
)

func defaults() *Config {
	return &Config{
		Host:               "127.0.0.1",
		Port:               18610,
		KeepaliveInterval:  DefaultKeepaliveInterval,
		PollInterval:       DefaultPollInterval,
		ChatTimeout:        DefaultChatTimeout,
		ImageTimeout:       DefaultImageTimeout,
		SessionIdleTTL:     DefaultSessionIdleTTL,
		MaxThreadTurns:     DefaultMaxThreadTurns,
		MediaRetentionDays: DefaultMediaRetention,
		MaxLogEntries:      DefaultMaxLogEntries,
		AutoApproveEgress:  true,
	}
}

// IsLoopbackHost reports whether host is a loopback address (127.0.0.0/8,
// ::1, or localhost) so the gateway can refuse cleartext non-loopback binds.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip.IsLoopback()
}

// Load resolves the effective configuration for dataDir. It applies defaults,
// then data/config.json, then .env, then process env vars, then validates the
// transport security constraints. Generated keys are persisted so restarts
// reuse them.
func Load(dataDir string) (*Config, error) {
	if dataDir == "" {
		dataDir = "data"
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("config: create data dir: %w", err)
	}

	cfg := defaults()
	cfg.DataDir = dataDir

	// Layer 1: persisted config.json.
	persisted, err := readPersisted(dataDir)
	if err != nil {
		return nil, err
	}
	if persisted != nil {
		applyPersisted(cfg, persisted)
	}

	// Layer 2: .env next to the data directory (does not override real env).
	if err := loadDotEnv(filepath.Join(dataDir, ".env")); err != nil {
		return nil, err
	}

	// Layer 3: process environment variables.
	applyEnv(cfg)

	if cfg.APIKey == "" {
		key, err := generateKey("m2a_", 24)
		if err != nil {
			return nil, fmt.Errorf("config: generate api key: %w", err)
		}
		cfg.APIKey = key
		cfg.KeysGenerated = true
	}
	if cfg.AdminKey == "" {
		key, err := generateKey("m2a_adm_", 24)
		if err != nil {
			return nil, fmt.Errorf("config: generate admin key: %w", err)
		}
		cfg.AdminKey = key
		cfg.KeysGenerated = true
	}

	if err := validateTransport(cfg); err != nil {
		return nil, err
	}
	if err := cfg.SaveKeys(cfg.APIKey, cfg.AdminKey); err != nil {
		return nil, fmt.Errorf("config: persist keys: %w", err)
	}
	return cfg, nil
}

// SaveKeys atomically persists the given keys (plus host/port) to
// data/config.json with mode 0600.
func (c *Config) SaveKeys(apiKey, adminKey string) error {
	c.APIKey = apiKey
	c.AdminKey = adminKey
	pc := persistedConfig{
		APIKey:   apiKey,
		AdminKey: adminKey,
		Host:     c.Host,
		Port:     c.Port,
	}
	return writeAtomic(filepath.Join(c.DataDir, "config.json"), pc, 0o600)
}

func readPersisted(dataDir string) (*persistedConfig, error) {
	path := filepath.Join(dataDir, "config.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	var pc persistedConfig
	if err := json.Unmarshal(raw, &pc); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	return &pc, nil
}

func applyPersisted(cfg *Config, pc *persistedConfig) {
	if pc.Host != "" {
		cfg.Host = pc.Host
	}
	if pc.Port != 0 {
		cfg.Port = pc.Port
	}
	if pc.APIKey != "" {
		cfg.APIKey = pc.APIKey
	}
	if pc.AdminKey != "" {
		cfg.AdminKey = pc.AdminKey
	}
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("MUSE_HOST"); v != "" {
		cfg.Host = v
	}
	if v := os.Getenv("MUSE_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			cfg.Port = port
		}
	}
	if v := os.Getenv("MUSE_TLS_CERT"); v != "" {
		cfg.TLSCertFile = v
	}
	if v := os.Getenv("MUSE_TLS_KEY"); v != "" {
		cfg.TLSKeyFile = v
	}
	if v := os.Getenv("MUSE_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("MUSE_PUBLIC_BASE"); v != "" {
		cfg.PublicBase = v
	}
	if v := os.Getenv("MUSE_API_KEY"); v != "" {
		cfg.APIKey = v
	}
	if v := os.Getenv("MUSE_ADMIN_KEY"); v != "" {
		cfg.AdminKey = v
	}
	if v := os.Getenv("MUSE_KEEPALIVE_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.KeepaliveInterval = d
		}
	}
	if v := os.Getenv("MUSE_POLL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.PollInterval = d
		}
	}
	if v := os.Getenv("MUSE_CHAT_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ChatTimeout = d
		}
	}
	if v := os.Getenv("MUSE_IMAGE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ImageTimeout = d
		}
	}
	if v := os.Getenv("MUSE_SESSION_IDLE_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.SessionIdleTTL = d
		}
	}
	if v := os.Getenv("MUSE_MAX_THREAD_TURNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxThreadTurns = n
		}
	}
	if v := os.Getenv("MUSE_MEDIA_RETENTION_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MediaRetentionDays = n
		}
	}
	if v := os.Getenv("MUSE_AUTO_APPROVE_EGRESS"); v != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			cfg.AutoApproveEgress = b
		}
	}
}

// loadDotEnv reads simple KEY=VALUE lines and exports them into the process
// environment without overwriting variables already set.
func loadDotEnv(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("config: read %s: %w", path, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("config: apply %s from .env: %w", key, err)
			}
		}
	}
	return nil
}

// validateTransport enforces the loopback-default, TLS-required security
// contract: any non-loopback bind must come with both TLS cert and key.
func validateTransport(cfg *Config) error {
	if IsLoopbackHost(cfg.Host) {
		return nil
	}
	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		return fmt.Errorf(
			"config: non-loopback host %q requires TLS: set both MUSE_TLS_CERT and MUSE_TLS_KEY (or bind 127.0.0.1)",
			cfg.Host,
		)
	}
	return nil
}

func writeAtomic(path string, value any, perm os.FileMode) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return fmt.Errorf("config: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("config: chmod temp: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("config: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("config: rename %s: %w", path, err)
	}
	return nil
}

func generateKey(prefix string, entropyBytes int) (string, error) {
	buf := make([]byte, entropyBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

// MaskKey redacts most of an API or admin key for safe startup logging.
func MaskKey(key string) string {
	if len(key) <= 12 {
		return "***"
	}
	prefixLen := 8
	if strings.HasPrefix(key, "m2a_adm_") && len(key) > 16 {
		prefixLen = 12
	}
	return key[:prefixLen] + "..." + key[len(key)-4:]
}

// Registry of public model names to gateway modes. Model names do not invoke
// any upstream model.set call; they only select local behavior.
var modelRegistry = []ModelSpec{
	{ID: "muse-chat", Mode: ModeChat, Description: "Muse chat assistant"},
	{ID: "muse-spark", Mode: ModeChat, Description: "Muse Spark fast chat"},
	{ID: "muse-spark-1.3", Mode: ModeChat, Description: "Muse Spark 1.3"},
	{ID: "gpt-4o", Mode: ModeChat, Description: "Chat mode alias for OpenAI-compatible clients"},
	{ID: "gpt-4o-mini", Mode: ModeChat, Description: "Chat mode alias (light)"},
	{ID: "deepseek-chat", Mode: ModeChat, Description: "Chat mode alias"},
	{ID: "muse-code", Mode: ModeCode, Description: "Muse coding mode with client-side tools"},
	{ID: "claude-sonnet-4", Mode: ModeCode, Description: "Code mode alias"},
	{ID: "claude", Mode: ModeCode, Description: "Code mode alias (short)"},
	{ID: "gpt-5", Mode: ModeCode, Description: "Code mode alias"},
	{ID: "codex", Mode: ModeCode, Description: "Code mode alias for Codex-style clients"},
	{ID: "muse-image", Mode: ModeImage, Description: "Muse image generation"},
	{ID: "dall-e-3", Mode: ModeImage, Description: "Image mode alias"},
	{ID: "gpt-image-1", Mode: ModeImage, Description: "Image mode alias"},
}

// ResolveModel maps a model name to its ModelSpec, defaulting to chat mode
// for unknown names so unknown clients still work.
func ResolveModel(name string) ModelSpec {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, m := range modelRegistry {
		if m.ID == name {
			return m
		}
	}
	return ModelSpec{ID: name, Mode: ModeChat, Description: "Unknown model, chat mode default"}
}

// AllModels returns the full registry of supported model specs.
func AllModels() []ModelSpec {
	out := make([]ModelSpec, len(modelRegistry))
	copy(out, modelRegistry)
	return out
}
