package config

import (
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("REDIRECT_STATUS_CODE", "")
	t.Setenv("IP_HASH_SALT", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() default error: %v", err)
	}
	if cfg.Port != "8080" || cfg.RedirectCode != 302 {
		t.Fatalf("unexpected defaults: port=%s redirect=%d", cfg.Port, cfg.RedirectCode)
	}
	if cfg.CacheTTL != 24*time.Hour {
		t.Fatalf("unexpected CacheTTL: %v", cfg.CacheTTL)
	}
}

func TestLoadProductionRejectsDefaultSalt(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("IP_HASH_SALT", "")

	if _, err := Load(); err == nil {
		t.Fatal("expected error when APP_ENV=production uses default IP_HASH_SALT")
	}

	t.Setenv("IP_HASH_SALT", "explicit-prod-salt-value")
	if _, err := Load(); err != nil {
		t.Fatalf("expected valid config with explicit salt, got %v", err)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("REDIRECT_STATUS_CODE", "404")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid REDIRECT_STATUS_CODE")
	}

	t.Setenv("REDIRECT_STATUS_CODE", "302")
	t.Setenv("ANALYTICS_BUFFER_SIZE", "10")
	t.Setenv("ANALYTICS_BATCH_SIZE", "50")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when ANALYTICS_BUFFER_SIZE < ANALYTICS_BATCH_SIZE")
	}
}
