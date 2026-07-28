package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")

	content := `
bark:
  key: "testkey"
sources:
  v2ex:
    enabled: true
    token: "testtoken"
`
	os.WriteFile(path, []byte(content), 0644)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Sources.V2EX.Interval != 120 {
		t.Errorf("default interval: got %d, want 120", cfg.Sources.V2EX.Interval)
	}
	if cfg.Sources.V2EX.TokenRenewBefore != 7 {
		t.Errorf("default renew: got %d, want 7", cfg.Sources.V2EX.TokenRenewBefore)
	}
	if cfg.Sources.RSS.Interval != 300 {
		t.Errorf("default RSS interval: got %d, want 300", cfg.Sources.RSS.Interval)
	}
	if cfg.Sources.RSS.MaxInterval != 21600 {
		t.Errorf("default RSS max interval: got %d, want 21600", cfg.Sources.RSS.MaxInterval)
	}
	if cfg.Bark.IsArchive {
		t.Error("default bark.is_archive: got true, want false")
	}
}

func TestLoadBarkArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	content := `
bark:
  key: "testkey"
  is_archive: true
sources:
  rss:
    enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Bark.IsArchive {
		t.Error("bark.is_archive: got false, want true")
	}
}

func TestLoadBarkDeviceKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	content := `
bark:
  device_keys:
    - "device-one"
    - "device-two"
sources:
  rss:
    enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Bark.DeviceKeys, ","); got != "device-one,device-two" {
		t.Fatalf("bark.device_keys = %q", got)
	}
	if cfg.Bark.Key != "" {
		t.Fatalf("legacy bark.key = %q, want empty", cfg.Bark.Key)
	}
}

func TestValidationBarkTargets(t *testing.T) {
	tests := []struct {
		name    string
		bark    string
		wantErr string
	}{
		{
			name:    "missing",
			bark:    "  {}",
			wantErr: "bark.device_keys is required",
		},
		{
			name: "legacy and list",
			bark: `
  key: "legacy-device"
  device_keys: ["device-one"]`,
			wantErr: "cannot both be set",
		},
		{
			name: "empty list item",
			bark: `
  device_keys: ["device-one", ""]`,
			wantErr: "device_keys[1] must not be empty",
		},
		{
			name: "duplicate list item",
			bark: `
  device_keys: ["device-one", "device-one"]`,
			wantErr: "device_keys[1] duplicates",
		},
		{
			name: "surrounding whitespace",
			bark: `
  device_keys: [" device-one"]`,
			wantErr: "must not contain surrounding whitespace",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.yaml")
			content := "bark:\n" + test.bark + "\nsources:\n  rss:\n    enabled: true\n"
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Load error = %v, want substring %q", err, test.wantErr)
			}
		})
	}
}

func TestValidationRSSMaxInterval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	content := `
bark:
  key: "testkey"
sources:
  rss:
    enabled: true
    interval: 600
    max_interval: 300
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("Load returned nil error")
	}
}

func TestValidationRSSProxy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	content := `
bark:
  key: "testkey"
sources:
  rss:
    enabled: true
    proxy: {enabled: true, type: "invalid", host: "127.0.0.1", port: 1080}
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("Load returned nil error")
	}
}

func TestLoadStateDirDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")

	content := `
bark:
  key: "testkey"
sources:
  v2ex:
    enabled: false
`
	os.WriteFile(path, []byte(content), 0644)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.StateDir == "" {
		t.Error("state_dir should have a default")
	}
}

func TestLoadStateDirSkipsDaemonValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := os.WriteFile(path, []byte("state_dir: /tmp/barks-cli\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	stateDir, err := LoadStateDir(path)
	if err != nil {
		t.Fatalf("LoadStateDir: %v", err)
	}
	if stateDir != "/tmp/barks-cli" {
		t.Fatalf("stateDir = %q", stateDir)
	}
}

func TestLoadCustomStateDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")

	content := `
bark:
  key: "testkey"
state_dir: "/custom/path"
sources:
  v2ex:
    enabled: false
`
	os.WriteFile(path, []byte(content), 0644)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.StateDir != "/custom/path" {
		t.Errorf("state_dir: got %q, want /custom/path", cfg.StateDir)
	}
}

func TestValidationMissingBarkTargets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")

	os.WriteFile(path, []byte("bark: {}\n"), 0644)

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for missing Bark target")
	}
}

func TestValidationMissingV2EXToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")

	content := `
bark:
  key: "testkey"
sources:
  v2ex:
    enabled: true
`
	os.WriteFile(path, []byte(content), 0644)

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for missing v2ex token")
	}
}

func TestValidationProxyType(t *testing.T) {
	tests := []struct {
		name    string
		proxy   string
		wantErr bool
	}{
		{"valid socks5", `proxy: {enabled: true, type: "socks5", host: "127.0.0.1", port: 1080}`, false},
		{"valid http", `proxy: {enabled: true, type: "http", host: "127.0.0.1", port: 8080}`, false},
		{"invalid type", `proxy: {enabled: true, type: "invalid", host: "127.0.0.1", port: 1080}`, true},
		{"missing port", `proxy: {enabled: true, type: "socks5", host: "127.0.0.1"}`, true},
		{"bad port", `proxy: {enabled: true, type: "socks5", host: "127.0.0.1", port: 99999}`, true},
		{"disabled proxy no validation", `proxy: {enabled: false, type: "invalid"}`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.yaml")
			content := "bark:\n  key: \"testkey\"\nsources:\n  v2ex:\n    enabled: true\n    token: \"tok\"\n    " + tt.proxy + "\n"
			os.WriteFile(path, []byte(content), 0644)

			_, err := Load(path)
			if tt.wantErr && err == nil {
				t.Error("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestExpandHome(t *testing.T) {
	home, _ := os.UserHomeDir()
	result := expandHome("~/test")
	expected := filepath.Join(home, "test")
	if result != expected {
		t.Errorf("expandHome: got %q, want %q", result, expected)
	}

	// Absolute path should pass through
	result = expandHome("/absolute/path")
	if result != "/absolute/path" {
		t.Errorf("expandHome absolute: got %q", result)
	}

	result = expandHome("~another-user/test")
	if result != "~another-user/test" {
		t.Errorf("expandHome named user: got %q", result)
	}

	t.Setenv("BARKS_TEST_STATE_DIR", "/env/path")
	result = expandHome("$BARKS_TEST_STATE_DIR/barks")
	if result != "/env/path/barks" {
		t.Errorf("expandHome environment variable: got %q", result)
	}
}

func TestDefaultStateDirEnv(t *testing.T) {
	os.Setenv("BARKS_STATE_DIR", "/env/path")
	defer os.Unsetenv("BARKS_STATE_DIR")

	got := defaultStateDir()
	if got != "/env/path" {
		t.Errorf("BARKS_STATE_DIR: got %q, want /env/path", got)
	}
}
