package config

import (
	"path/filepath"
	"testing"
)

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-exist.json")
	cfg, err := Load(missing)
	if err != nil {
		t.Fatalf("Load missing file returned error: %v", err)
	}
	if cfg.Server.Bind != "0.0.0.0" || cfg.Server.Port != 15029 {
		t.Fatalf("unexpected default server bind/port: %s:%d", cfg.Server.Bind, cfg.Server.Port)
	}
	if got := cfg.ListenAddr(); got != "0.0.0.0:15029" {
		t.Fatalf("unexpected default ListenAddr: %s", got)
	}
	if cfg.Logging.Dir != "logs" || cfg.Logging.Level != "info" {
		t.Fatalf("unexpected default logging config: %+v", cfg.Logging)
	}
}

func TestLoadAppliesEnvOverrides(t *testing.T) {
	t.Setenv("Server__Port", "18080")
	t.Setenv("Server__Bind", "127.0.0.1")
	t.Setenv("Logging__Dir", "/data/custom-logs")
	t.Setenv("Logging__Level", "debug")
	t.Setenv("Jwt__SigningKey", "env-signing-key-at-least-32-bytes-long")
	t.Setenv("NativeMemory__GCMemoryLimitBytes", "134217728")
	t.Setenv("NativeMemory__GOGC", "80")
	t.Setenv("NativeMemory__FreeOSMemoryIdleSeconds", "120")

	cfg, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if got := cfg.ListenAddr(); got != "127.0.0.1:18080" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1:18080", got)
	}
	if cfg.Logging.Dir != "/data/custom-logs" || cfg.Logging.Level != "debug" {
		t.Fatalf("Logging = %+v, want dir=/data/custom-logs level=debug", cfg.Logging)
	}
	if cfg.Jwt.SigningKey != "env-signing-key-at-least-32-bytes-long" {
		t.Fatalf("Jwt.SigningKey = %q", cfg.Jwt.SigningKey)
	}
	if cfg.NativeMemory.GCMemoryLimitBytes != 134217728 || cfg.NativeMemory.GOGC != 80 || cfg.NativeMemory.FreeOSMemoryIdleSeconds != 120 {
		t.Fatalf("NativeMemory = %+v", cfg.NativeMemory)
	}
}

func TestLoadIgnoresInvalidNumericEnvOverrides(t *testing.T) {
	t.Setenv("NativeMemory__GCMemoryLimitBytes", "-1")
	t.Setenv("NativeMemory__GOGC", "invalid")
	t.Setenv("NativeMemory__FreeOSMemoryIdleSeconds", "-5")

	cfg, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.NativeMemory.GCMemoryLimitBytes != 0 || cfg.NativeMemory.GOGC != 50 || cfg.NativeMemory.FreeOSMemoryIdleSeconds != 60 {
		t.Fatalf("invalid env should preserve defaults, got %+v", cfg.NativeMemory)
	}
}
