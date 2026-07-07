package config

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config represents the top-level configuration.
type Config struct {
	Bark     BarkConfig    `yaml:"bark"`
	Sources  SourcesConfig `yaml:"sources"`
	StateDir string        `yaml:"state_dir"`
}

// BarkConfig holds the Bark push service configuration.
type BarkConfig struct {
	Key        string           `yaml:"key"`
	Encryption EncryptionConfig `yaml:"encryption"`
}

// EncryptionConfig holds optional end-to-end encryption settings for Bark.
type EncryptionConfig struct {
	Enabled   bool   `yaml:"enabled"`
	Algorithm string `yaml:"algorithm"` // AES128, AES192, AES256
	Mode      string `yaml:"mode"`      // CBC, ECB, GCM
	Key       string `yaml:"key"`       // 16/24/32 chars depending on algorithm
	IV        string `yaml:"iv"`        // 16 chars for CBC/ECB, 12 for GCM
}

// SourcesConfig holds configuration for all notification sources.
type SourcesConfig struct {
	V2EX V2EXConfig `yaml:"v2ex"`
}

// V2EXConfig holds V2EX-specific configuration.
type V2EXConfig struct {
	Enabled          bool   `yaml:"enabled"`
	Token            string `yaml:"token"`
	Interval         int    `yaml:"interval"`           // default poll interval in seconds
	TokenRenewBefore int    `yaml:"token_renew_before"` // days before expiry to renew
}

// Load reads and parses a YAML configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	cfg := &Config{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}

	// Set defaults
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if cfg.Sources.V2EX.Interval <= 0 {
		cfg.Sources.V2EX.Interval = 120
	}
	if cfg.Sources.V2EX.TokenRenewBefore <= 0 {
		cfg.Sources.V2EX.TokenRenewBefore = 7
	}

	// Expand ~ and env vars in state directory path
	cfg.StateDir = expandHome(cfg.StateDir)

	return cfg, nil
}

// defaultStateDir returns the platform-appropriate state directory.
// Respects BARKS_STATE_DIR env var, otherwise uses os.UserConfigDir().
func defaultStateDir() string {
	if dir := os.Getenv("BARKS_STATE_DIR"); dir != "" {
		return dir
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "barks")
	}
	// Ultimate fallback
	return "~/.config/barks"
}

// expandHome expands a leading ~ to the user's home directory.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}
