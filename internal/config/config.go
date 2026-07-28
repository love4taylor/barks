package config

import (
	"fmt"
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
	Key        string           `yaml:"key"`         // legacy single-device configuration
	DeviceKeys []string         `yaml:"device_keys"` // preferred single- or multi-device configuration
	IsArchive  bool             `yaml:"is_archive"`
	Encryption EncryptionConfig `yaml:"encryption"`
}

// EncryptionConfig holds optional end-to-end encryption settings for Bark.
type EncryptionConfig struct {
	Enabled   bool   `yaml:"enabled"`
	Algorithm string `yaml:"algorithm"` // AES128, AES192, AES256
	Mode      string `yaml:"mode"`      // CBC, ECB, GCM
	Key       string `yaml:"key"`       // 16/24/32 chars depending on algorithm
	IV        string `yaml:"iv"`        // deprecated: ignored; a random IV is generated per push
}

// ProxyConfig holds optional SOCKS/HTTP proxy settings for outbound API calls.
type ProxyConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Type     string `yaml:"type"` // socks4, socks5, socks5h, http
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"` // optional
	Password string `yaml:"password"` // optional
}

// SourcesConfig holds configuration for all notification sources.
type SourcesConfig struct {
	V2EX V2EXConfig `yaml:"v2ex"`
	RSS  RSSConfig  `yaml:"rss"`
}

// V2EXConfig holds V2EX-specific configuration.
type V2EXConfig struct {
	Enabled          bool         `yaml:"enabled"`
	Token            string       `yaml:"token"`
	Interval         int          `yaml:"interval"`           // default poll interval in seconds
	TokenRenewBefore int          `yaml:"token_renew_before"` // days before expiry to renew
	Proxy            *ProxyConfig `yaml:"proxy"`              // optional per-source proxy
}

// RSSConfig holds RSS/Atom subscription polling settings.
type RSSConfig struct {
	Enabled     bool         `yaml:"enabled"`
	Interval    int          `yaml:"interval"`     // minimum polling interval in seconds
	MaxInterval int          `yaml:"max_interval"` // maximum adaptive interval in seconds
	Proxy       *ProxyConfig `yaml:"proxy"`        // optional per-source proxy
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
	if cfg.Sources.RSS.Interval <= 0 {
		cfg.Sources.RSS.Interval = 300
	}
	if cfg.Sources.RSS.MaxInterval <= 0 {
		cfg.Sources.RSS.MaxInterval = max(6*60*60, cfg.Sources.RSS.Interval)
	}

	// Expand ~ and env vars in state directory path
	cfg.StateDir = expandHome(cfg.StateDir)

	// Validate
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("config validation: %w", err)
	}

	return cfg, nil
}

// LoadStateDir reads only the state directory needed by maintenance commands.
// It intentionally skips daemon credential and source validation.
func LoadStateDir(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var cfg struct {
		StateDir string `yaml:"state_dir"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return "", err
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	return expandHome(cfg.StateDir), nil
}

// validate checks required fields are present.
func (c *Config) validate() error {
	if err := validateBarkTargets(c.Bark); err != nil {
		return err
	}

	if c.Bark.Encryption.Enabled {
		if c.Bark.Encryption.Algorithm == "" {
			return fmt.Errorf("encryption.algorithm is required when encryption is enabled")
		}
		if c.Bark.Encryption.Mode == "" {
			return fmt.Errorf("encryption.mode is required when encryption is enabled")
		}
		if c.Bark.Encryption.Key == "" {
			return fmt.Errorf("encryption.key is required when encryption is enabled")
		}
	}

	if c.Sources.V2EX.Enabled {
		if c.Sources.V2EX.Token == "" {
			return fmt.Errorf("sources.v2ex.token is required when v2ex is enabled")
		}
		if err := validateProxy(c.Sources.V2EX.Proxy, "sources.v2ex.proxy"); err != nil {
			return err
		}
	}
	if c.Sources.RSS.Enabled {
		if c.Sources.RSS.MaxInterval < c.Sources.RSS.Interval {
			return fmt.Errorf("sources.rss.max_interval must be greater than or equal to sources.rss.interval")
		}
		if err := validateProxy(c.Sources.RSS.Proxy, "sources.rss.proxy"); err != nil {
			return err
		}
	}

	return nil
}

func validateBarkTargets(b BarkConfig) error {
	if b.Key != "" && len(b.DeviceKeys) > 0 {
		return fmt.Errorf("bark.key and bark.device_keys cannot both be set")
	}
	if b.Key == "" && len(b.DeviceKeys) == 0 {
		return fmt.Errorf("bark.device_keys is required (or use legacy bark.key)")
	}
	if b.Key != "" {
		if strings.TrimSpace(b.Key) != b.Key {
			return fmt.Errorf("bark.key must not contain surrounding whitespace")
		}
		return nil
	}

	seen := make(map[string]struct{}, len(b.DeviceKeys))
	for index, key := range b.DeviceKeys {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("bark.device_keys[%d] must not be empty", index)
		}
		if strings.TrimSpace(key) != key {
			return fmt.Errorf("bark.device_keys[%d] must not contain surrounding whitespace", index)
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("bark.device_keys[%d] duplicates an earlier device key", index)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func validateProxy(p *ProxyConfig, path string) error {
	if p == nil || !p.Enabled {
		return nil
	}
	switch p.Type {
	case "socks4", "socks5", "socks5h", "http":
	default:
		return fmt.Errorf("%s.type must be one of: socks4, socks5, socks5h, http", path)
	}
	if p.Host == "" {
		return fmt.Errorf("%s.host is required when proxy is enabled", path)
	}
	if p.Port <= 0 || p.Port > 65535 {
		return fmt.Errorf("%s.port must be between 1 and 65535", path)
	}
	return nil
}

// defaultStateDir returns the platform-appropriate state directory.
func defaultStateDir() string {
	if dir := os.Getenv("BARKS_STATE_DIR"); dir != "" {
		return dir
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "barks")
	}
	return "~/.config/barks"
}

// expandHome expands a leading ~ to the user's home directory.
func expandHome(path string) string {
	path = os.ExpandEnv(path)
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~/"))
}
