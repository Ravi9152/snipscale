package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings loaded from environment variables (12-factor).
type Config struct {
	Port            string
	BaseURL         string
	Environment     string
	LogLevel        string
	ShutdownTimeout time.Duration

	// Data stores
	StorageBackend      string // "postgres" (default) or "firestore"
	CacheBackend        string // "redis" (default) or "memory"
	DatabaseURL         string
	DBMaxConns          int32
	DBMinConns          int32
	FirestoreProjectID  string
	FirestoreDatabaseID string
	RedisAddr           string
	RedisPass           string
	RedisDB             int

	// Caching
	CacheTTL         time.Duration
	NegativeCacheTTL time.Duration

	// Rate Limiting (sliding-window per client IP)
	RateLimitEnabled    bool
	RateLimitFailOpen   bool
	WriteRateLimit      int
	WriteRateWindow     time.Duration
	RedirectRateLimit   int
	RedirectRateWindow  time.Duration
	AnalyticsRateLimit  int
	AnalyticsRateWindow time.Duration
	TrustProxyHeaders   bool

	// Analytics async pipeline
	AnalyticsBufferSize    int
	AnalyticsBatchSize     int
	AnalyticsFlushInterval time.Duration
	AnalyticsWorkers       int
	IPHashSalt             string

	// Security & Shortener
	FeistelSecret    uint64
	MaxURLLength     int
	AllowPrivateIPs  bool
	ProtectDemoLinks bool
	SeedDemoData     bool
	GitHubURL        string
	AuthorName       string
	CORSOrigins      []string
	RedirectCode     int // 302 (recommended for analytics accuracy) or 301
}

// Load parses environment variables with production-safe defaults.
func Load() (*Config, error) {
	cfg := &Config{
		Port:                   getEnv("PORT", "8080"),
		BaseURL:                strings.TrimRight(getEnv("BASE_URL", "http://localhost:8080"), "/"),
		Environment:            getEnv("APP_ENV", "development"),
		LogLevel:               getEnv("LOG_LEVEL", "info"),
		ShutdownTimeout:        getDuration("SHUTDOWN_TIMEOUT", 10*time.Second),
		StorageBackend:         strings.ToLower(getEnv("STORAGE_BACKEND", "postgres")),
		CacheBackend:           strings.ToLower(getEnv("CACHE_BACKEND", "redis")),
		DatabaseURL:            getEnv("DATABASE_URL", "postgres://snipscale:snipscale@localhost:5432/snipscale?sslmode=disable"),
		DBMaxConns:             int32(getInt("DB_MAX_CONNS", 20)),
		DBMinConns:             int32(getInt("DB_MIN_CONNS", 4)),
		FirestoreProjectID:     getEnv("FIRESTORE_PROJECT_ID", ""),
		FirestoreDatabaseID:    getEnv("FIRESTORE_DATABASE_ID", ""),
		RedisAddr:              getEnv("REDIS_ADDR", "localhost:6379"),
		RedisPass:              getEnv("REDIS_PASSWORD", ""),
		RedisDB:                getInt("REDIS_DB", 0),
		CacheTTL:               getDuration("CACHE_TTL", 24*time.Hour),
		NegativeCacheTTL:       getDuration("NEGATIVE_CACHE_TTL", 30*time.Second),
		RateLimitEnabled:       getBool("RATE_LIMIT_ENABLED", true),
		RateLimitFailOpen:      getBool("RATE_LIMIT_FAIL_OPEN", true),
		WriteRateLimit:         getInt("RATE_LIMIT_WRITE_MAX", 15),
		WriteRateWindow:        getDuration("RATE_LIMIT_WRITE_WINDOW", time.Minute),
		RedirectRateLimit:      getInt("RATE_LIMIT_REDIRECT_MAX", 120),
		RedirectRateWindow:     getDuration("RATE_LIMIT_REDIRECT_WINDOW", time.Minute),
		AnalyticsRateLimit:     getInt("RATE_LIMIT_ANALYTICS_MAX", 60),
		AnalyticsRateWindow:    getDuration("RATE_LIMIT_ANALYTICS_WINDOW", time.Minute),
		TrustProxyHeaders:      getBool("TRUST_PROXY_HEADERS", true),
		AnalyticsBufferSize:    getInt("ANALYTICS_BUFFER_SIZE", 8192),
		AnalyticsBatchSize:     getInt("ANALYTICS_BATCH_SIZE", 50),
		AnalyticsFlushInterval: getDuration("ANALYTICS_FLUSH_INTERVAL", 500*time.Millisecond),
		AnalyticsWorkers:       getInt("ANALYTICS_WORKERS", 2),
		IPHashSalt:             getEnv("IP_HASH_SALT", "snipscale-dev-salt-change-in-prod"),
		FeistelSecret:          getUint64("FEISTEL_SECRET", 0x9E3779B97F4A7C15),
		MaxURLLength:           getInt("MAX_URL_LENGTH", 2048),
		AllowPrivateIPs:        getBool("ALLOW_PRIVATE_IPS", true),
		ProtectDemoLinks:       getBool("PROTECT_DEMO_LINKS", true),
		SeedDemoData:           getBool("SEED_DEMO_DATA", false),
		GitHubURL:              getEnv("GITHUB_URL", ""),
		AuthorName:             getEnv("AUTHOR_NAME", ""),
		CORSOrigins:            splitCSV(getEnv("CORS_ORIGINS", "*")),
		RedirectCode:           getInt("REDIRECT_STATUS_CODE", 302),
	}

	if cfg.RedirectCode != 301 && cfg.RedirectCode != 302 && cfg.RedirectCode != 307 {
		return nil, fmt.Errorf("REDIRECT_STATUS_CODE must be 301, 302, or 307, got %d", cfg.RedirectCode)
	}
	if cfg.WriteRateLimit <= 0 || cfg.RedirectRateLimit <= 0 || cfg.AnalyticsRateLimit <= 0 {
		return nil, fmt.Errorf("rate limits must be positive integers")
	}
	if cfg.AnalyticsBatchSize <= 0 || cfg.AnalyticsBufferSize < cfg.AnalyticsBatchSize {
		return nil, fmt.Errorf("ANALYTICS_BUFFER_SIZE must be >= ANALYTICS_BATCH_SIZE > 0")
	}
	if strings.EqualFold(cfg.Environment, "production") && cfg.IPHashSalt == "snipscale-dev-salt-change-in-prod" {
		return nil, fmt.Errorf("IP_HASH_SALT must be explicitly configured when APP_ENV=production")
	}
	return cfg, nil
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func getUint64(key string, fallback uint64) uint64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseUint(v, 0, 64); err == nil {
			return n
		}
	}
	return fallback
}

func getBool(key string, fallback bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func getDuration(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}
