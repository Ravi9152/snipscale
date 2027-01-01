package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/snipscale/snipscale/internal/analytics"
	"github.com/snipscale/snipscale/internal/api"
	"github.com/snipscale/snipscale/internal/base62"
	"github.com/snipscale/snipscale/internal/cache"
	"github.com/snipscale/snipscale/internal/config"
	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/ratelimit"
	"github.com/snipscale/snipscale/internal/store"
)

//go:embed web/*
var embeddedWeb embed.FS

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Connect primary storage backend: Firestore Enterprise (Starter Tier) or PostgreSQL.
	var repo store.Repository
	if cfg.StorageBackend == "firestore" {
		fsStore, fErr := store.NewFirestore(ctx, cfg.FirestoreProjectID, cfg.FirestoreDatabaseID)
		if fErr != nil {
			logger.Error("failed to initialize firestore", "err", fErr)
			os.Exit(1)
		}
		repo = fsStore
		logger.Info("firestore connected", "project", cfg.FirestoreProjectID, "database", cfg.FirestoreDatabaseID)
	} else {
		pgStore, pErr := store.NewPostgres(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBMinConns)
		if pErr != nil {
			logger.Error("failed to initialize postgres", "err", pErr)
			os.Exit(1)
		}
		repo = pgStore
		logger.Info("postgres connected and migrated")
	}
	defer repo.Close()

	reg := metrics.NewRegistry()
	codec := base62.NewCodec(cfg.FeistelSecret)

	// Connect cache & rate limiter backend: Redis Lua (Docker/BYOP) or in-memory (single-instance Cloud Run Starter Tier).
	var (
		redisClient *redis.Client
		linkCache   cache.LinkResolver
		limiter     ratelimit.RateLimiter
	)
	if cfg.CacheBackend == "memory" {
		linkCache = cache.NewMemoryCache(cfg.CacheTTL, cfg.NegativeCacheTTL, reg)
		limiter = ratelimit.NewMemoryLimiter()
		logger.Info("using in-memory cache-aside and sliding-window rate limiter")
	} else {
		redisClient = redis.NewClient(&redis.Options{
			Addr:         cfg.RedisAddr,
			Password:     cfg.RedisPass,
			DB:           cfg.RedisDB,
			DialTimeout:  5 * time.Second,
			ReadTimeout:  2 * time.Second,
			WriteTimeout: 2 * time.Second,
			PoolSize:     32,
		})
		defer func() { _ = redisClient.Close() }()

		if err := redisClient.Ping(ctx).Err(); err != nil {
			logger.Warn("redis ping failed on startup; continuing with degraded cache/rate-limit", "err", err)
		} else {
			logger.Info("redis connected", "addr", cfg.RedisAddr)
		}
		linkCache = cache.NewLinkCache(redisClient, cfg.CacheTTL, cfg.NegativeCacheTTL, reg)
		limiter = ratelimit.NewLimiter(redisClient, cfg.RateLimitFailOpen)
	}
	broker := analytics.NewBroker()

	collector := analytics.NewCollector(
		repo,
		reg,
		broker,
		logger,
		cfg.IPHashSalt,
		cfg.AnalyticsBufferSize,
		cfg.AnalyticsBatchSize,
		cfg.AnalyticsWorkers,
		cfg.AnalyticsFlushInterval,
	)
	collector.Start()

	// Optional idempotent demo seed when explicitly enabled.
	if strings.EqualFold(os.Getenv("SEED_DEMO_DATA"), "true") {
		if err := seedDemoData(ctx, repo, linkCache, codec, cfg.IPHashSalt, logger); err != nil {
			logger.Warn("demo seed skipped/failed", "err", err)
		}
	}

	staticFS, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		logger.Error("failed to load embedded dashboard assets", "err", err)
		os.Exit(1)
	}

	srv := api.NewServer(cfg, repo, linkCache, codec, limiter, redisClient, collector, broker, reg, logger)
	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Router(staticFS),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      0, // Disabled so long-lived SSE streams stay open
		IdleTimeout:       60 * time.Second,
	}

	// Start server in background goroutine.
	errCh := make(chan error, 1)
	go func() {
		logger.Info("snipscale listening", "port", cfg.Port, "env", cfg.Environment)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// Wait for SIGINT/SIGTERM or fatal HTTP error.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig.String())
	case err := <-errCh:
		logger.Error("http server crashed", "err", err)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http graceful shutdown failed", "err", err)
	}
	collector.Stop(shutdownCtx)
	logger.Info("snipscale exited cleanly")
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func seedDemoData(
	ctx context.Context,
	repo store.Repository,
	linkCache cache.LinkResolver,
	codec *base62.Codec,
	salt string,
	logger *slog.Logger,
) error {
	_, total, err := repo.ListLinks(ctx, "", 1, 0)
	if err != nil || total > 0 {
		return err
	}

	samples := []struct {
		url    string
		custom string
		clicks int
	}{
		{"https://github.com/redis/redis", "redis-gh", 48},
		{"https://go.dev/doc/effective_go", "go-guide", 37},
		{"https://www.postgresql.org/docs/current/indexes.html", "pg-index", 29},
		{"https://docs.github.com/en/actions", "", 22},
		{"https://kubernetes.io/docs/concepts/overview/", "", 16},
	}

	referrers := []string{"Direct", "github.com", "linkedin.com", "x.com", "news.ycombinator.com"}
	devices := []struct {
		device  string
		browser string
		os      string
	}{
		{"Desktop", "Chrome", "macOS"},
		{"Desktop", "Firefox", "Linux"},
		{"Desktop", "Edge", "Windows"},
		{"Mobile", "Safari", "iOS"},
		{"Mobile", "Chrome", "Android"},
		{"API / Bot", "curl", "Linux"},
	}

	now := time.Now().UTC()
	var events []store.ClickEvent
	for _, s := range samples {
		link := &store.Link{
			OriginalURL: s.url,
			IsCustom:    s.custom != "",
		}
		if s.custom != "" {
			link.ShortCode = s.custom
		} else {
			id, err := repo.NextLinkID(ctx)
			if err != nil {
				return err
			}
			code, err := codec.EncodeID(uint64(id))
			if err != nil {
				return err
			}
			link.ID = id
			link.ShortCode = code
		}
		if err := repo.CreateLink(ctx, link); err != nil {
			continue
		}
		_ = linkCache.Set(ctx, link)

		for i := 0; i < s.clicks; i++ {
			offsetMin := rand.IntN(22 * 60)
			d := devices[rand.IntN(len(devices))]
			events = append(events, store.ClickEvent{
				ShortCode:  link.ShortCode,
				ClickedAt:  now.Add(-time.Duration(offsetMin) * time.Minute),
				IPHash:     analytics.HashIP("203.0.113."+string(rune('0'+rand.IntN(9)))+string(rune('0'+rand.IntN(9))), salt),
				Referrer:   referrers[rand.IntN(len(referrers))],
				DeviceType: d.device,
				Browser:    d.browser,
				OS:         d.os,
				CacheHit:   rand.IntN(100) < 88, // ~88% realistic hot cache hit rate
			})
		}
	}

	if err := repo.InsertClickBatch(ctx, events); err != nil {
		return err
	}
	logger.Info("seeded demo links and analytics", "links", len(samples), "clicks", len(events))
	return nil
}
