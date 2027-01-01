package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/snipscale/snipscale/internal/analytics"
	"github.com/snipscale/snipscale/internal/base62"
	"github.com/snipscale/snipscale/internal/cache"
	"github.com/snipscale/snipscale/internal/config"
	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/middleware"
	"github.com/snipscale/snipscale/internal/ratelimit"
	"github.com/snipscale/snipscale/internal/store"
)

// Server wires HTTP handlers to persistence, caching, rate limiting, and analytics.
type Server struct {
	cfg            *config.Config
	repo           store.Repository
	cache          cache.LinkResolver
	codec          *base62.Codec
	limiter        ratelimit.RateLimiter
	redis          *redis.Client
	collector      *analytics.Collector
	broker         *analytics.Broker
	metrics        *metrics.Registry
	logger         *slog.Logger
	writePolicy    ratelimit.Policy
	redirectPolicy ratelimit.Policy
	analyticsPol   ratelimit.Policy
	probePolicy    ratelimit.Policy
	startTime      time.Time
}

// NewServer constructs a fully wired API Server.
func NewServer(
	cfg *config.Config,
	repo store.Repository,
	linkCache cache.LinkResolver,
	codec *base62.Codec,
	limiter ratelimit.RateLimiter,
	redisClient *redis.Client,
	collector *analytics.Collector,
	broker *analytics.Broker,
	reg *metrics.Registry,
	logger *slog.Logger,
) *Server {
	return &Server{
		cfg:       cfg,
		repo:      repo,
		cache:     linkCache,
		codec:     codec,
		limiter:   limiter,
		redis:     redisClient,
		collector: collector,
		broker:    broker,
		metrics:   reg,
		logger:    logger,
		writePolicy: ratelimit.Policy{
			Name:   "create_link",
			Limit:  cfg.WriteRateLimit,
			Window: cfg.WriteRateWindow,
		},
		redirectPolicy: ratelimit.Policy{
			Name:   "redirect",
			Limit:  cfg.RedirectRateLimit,
			Window: cfg.RedirectRateWindow,
		},
		analyticsPol: ratelimit.Policy{
			Name:   "analytics",
			Limit:  cfg.AnalyticsRateLimit,
			Window: cfg.AnalyticsRateWindow,
		},
		// Dedicated compact policy so recruiters can trigger HTTP 429 live in the Burst Lab.
		probePolicy: ratelimit.Policy{
			Name:   "burst_probe",
			Limit:  10,
			Window: 15 * time.Second,
		},
		startTime: time.Now(),
	}
}

type createLinkRequest struct {
	URL         string `json:"url"`
	CustomAlias string `json:"custom_alias,omitempty"`
	ExpiresIn   string `json:"expires_in,omitempty"` // e.g., "1h", "24h", "7d", "30d"
}

// HandleCreateLink shortens a URL using collision-free Feistel+Base62 or a custom alias.
func (s *Server) HandleCreateLink(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16) // 64 KB cap
	var req createLinkRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}

	cleanURL, err := ValidateURL(req.URL, s.cfg.MaxURLLength, s.cfg.AllowPrivateIPs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	expiresAt, err := parseExpiry(req.ExpiresIn)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	alias := strings.TrimSpace(req.CustomAlias)
	var link *store.Link

	if alias != "" {
		if err := base62.ValidateCustomAlias(alias); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		link = &store.Link{
			ShortCode:   alias,
			OriginalURL: cleanURL,
			IsCustom:    true,
			ExpiresAt:   expiresAt,
		}
		if err := s.repo.CreateLink(r.Context(), link); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				writeError(w, http.StatusConflict, "custom alias is already in use")
				return
			}
			s.logger.Error("create custom link failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to create link")
			return
		}
	} else {
		// Collision-free path: sequence ID -> bijective 4-round Feistel -> 7-char Base62.
		id, err := s.repo.NextLinkID(r.Context())
		if err != nil {
			s.logger.Error("next link id failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to allocate link id")
			return
		}
		code, err := s.codec.EncodeID(uint64(id))
		if err != nil {
			s.logger.Error("base62 encode failed", "id", id, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to encode short code")
			return
		}
		link = &store.Link{
			ID:          id,
			ShortCode:   code,
			OriginalURL: cleanURL,
			IsCustom:    false,
			ExpiresAt:   expiresAt,
		}
		if err := s.repo.CreateLink(r.Context(), link); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				writeError(w, http.StatusConflict, "short code collision detected")
				return
			}
			s.logger.Error("create link failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to create link")
			return
		}
	}

	// Warm Redis cache immediately for low-latency first click.
	if s.cache != nil {
		if err := s.cache.Set(r.Context(), link); err != nil {
			s.logger.Warn("cache warm failed", "code", link.ShortCode, "err", err)
		}
	}
	s.metrics.LinksCreatedTotal.Add(1)

	link.ShortURL = s.buildShortURL(r, link.ShortCode)
	writeJSON(w, http.StatusCreated, link)
}

// HandleRedirect resolves a short code via Redis cache-aside and emits async click analytics.
func (s *Server) HandleRedirect(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PathValue("code"))
	if code == "" || strings.Contains(code, ".") {
		http.NotFound(w, r)
		return
	}

	var (
		targetURL string
		cacheHit  bool
		err       error
	)

	if s.cache != nil {
		res, rErr := s.cache.Resolve(r.Context(), code, s.repo.GetLink)
		err = rErr
		if rErr == nil {
			targetURL = res.OriginalURL
			cacheHit = res.CacheHit
		}
	} else {
		link, dbErr := s.repo.GetLink(r.Context(), code)
		err = dbErr
		if dbErr == nil {
			if link.Expired {
				err = store.ErrExpired
			} else {
				targetURL = link.OriginalURL
			}
		}
	}

	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("X-Cache", "MISS-NEG")
			writeError(w, http.StatusNotFound, "short link not found")
			return
		}
		if errors.Is(err, store.ErrExpired) {
			writeError(w, http.StatusGone, "short link has expired")
			return
		}
		s.logger.Error("redirect resolution failed", "code", code, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to resolve link")
		return
	}

	if cacheHit {
		w.Header().Set("X-Cache", "HIT")
	} else {
		w.Header().Set("X-Cache", "MISS")
	}
	w.Header().Set("Cache-Control", "no-store")
	s.metrics.RedirectsTotal.Add(1)

	// Asynchronous non-blocking analytics pipeline.
	if s.collector != nil {
		s.collector.Record(
			code,
			middleware.ClientIP(r, s.cfg.TrustProxyHeaders),
			r.UserAgent(),
			r.Referer(),
			cacheHit,
		)
	}

	http.Redirect(w, r, targetURL, s.cfg.RedirectCode)
}

// HandleListLinks returns paginated links with optional search query.
func (s *Server) HandleListLinks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}

	// Check demo protection before mutating links.
	links, total, err := s.repo.ListLinks(r.Context(), q, limit, offset)
	if err != nil {
		s.logger.Error("list links failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list links")
		return
	}
	for i := range links {
		links[i].ShortURL = s.buildShortURL(r, links[i].ShortCode)
		links[i].IsDemo = s.isDemoLink(&links[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":  links,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// HandleGetLink returns metadata for one short link.
func (s *Server) HandleGetLink(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	link, err := s.repo.GetLink(r.Context(), code)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "link not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch link")
		return
	}
	link.ShortURL = s.buildShortURL(r, link.ShortCode)
	link.IsDemo = s.isDemoLink(link)
	writeJSON(w, http.StatusOK, link)
}

// HandleDeleteLink deletes a short link from the active store and invalidates cache.
// Seeded showcase links are protected when PROTECT_DEMO_LINKS=true.
func (s *Server) HandleDeleteLink(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if s.cfg.ProtectDemoLinks {
		existing, err := s.repo.GetLink(r.Context(), code)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "link not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to inspect link")
			return
		}
		if s.isDemoLink(existing) {
			writeError(w, http.StatusForbidden, "seeded showcase links are read-only on this public demo")
			return
		}
	}
	if err := s.repo.DeleteLink(r.Context(), code); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "link not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete link")
		return
	}
	if s.cache != nil {
		_ = s.cache.Delete(r.Context(), code)
	}
	s.metrics.LinksDeletedTotal.Add(1)
	w.WriteHeader(http.StatusNoContent)
}

// HandleLinkAnalytics returns time-series and breakdowns for a single link.
func (s *Server) HandleLinkAnalytics(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	rng := r.URL.Query().Get("range")
	summary, err := s.repo.GetLinkAnalytics(r.Context(), code, rng)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "link not found")
			return
		}
		s.logger.Error("link analytics failed", "code", code, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to compute analytics")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// HandleMeta returns static runtime metadata without hitting the database,
// ensuring the GitHub link, author name, and runtime mode badges always render.
func (s *Server) HandleMeta(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"storage_backend":    s.cfg.StorageBackend,
		"cache_backend":      s.cfg.CacheBackend,
		"demo_seed_active":   s.cfg.SeedDemoData,
		"protect_demo_links": s.cfg.ProtectDemoLinks,
		"github_url":         s.cfg.GitHubURL,
		"author_name":        s.cfg.AuthorName,
		"environment":        s.cfg.Environment,
		"uptime_seconds":     int64(time.Since(s.startTime).Seconds()),
		"rate_policies": map[string]any{
			"create_link": map[string]any{
				"limit":          s.writePolicy.Limit,
				"window_seconds": int(s.writePolicy.Window.Seconds()),
			},
			"redirect": map[string]any{
				"limit":          s.redirectPolicy.Limit,
				"window_seconds": int(s.redirectPolicy.Window.Seconds()),
			},
			"burst_probe": map[string]any{
				"limit":          s.probePolicy.Limit,
				"window_seconds": int(s.probePolicy.Window.Seconds()),
			},
		},
	})
}

// HandleOverview returns global dashboard KPIs, charts, top links, and runtime metrics.
func (s *Server) HandleOverview(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	overview, err := s.repo.GetOverview(r.Context(), rng)
	if err != nil {
		s.logger.Error("overview query failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load overview")
		return
	}
	for i := range overview.TopLinks {
		overview.TopLinks[i].ShortURL = s.buildShortURL(r, overview.TopLinks[i].ShortCode)
		overview.TopLinks[i].IsDemo = s.isDemoLink(&overview.TopLinks[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range":              normalizeRange(rng),
		"total_links":        overview.TotalLinks,
		"total_clicks":       overview.TotalClicks,
		"unique_visitors":    overview.UniqueVisitors,
		"top_links":          overview.TopLinks,
		"series":             overview.Series,
		"devices":            overview.Devices,
		"browsers":           overview.Browsers,
		"referrers":          overview.Referrers,
		"recent_clicks":      overview.RecentClicks,
		"runtime":            s.metrics.Snapshot(),
		"uptime_seconds":     int64(time.Since(s.startTime).Seconds()),
		"storage_backend":    s.cfg.StorageBackend,
		"cache_backend":      s.cfg.CacheBackend,
		"demo_seed_active":   s.cfg.SeedDemoData,
		"protect_demo_links": s.cfg.ProtectDemoLinks,
		"github_url":         s.cfg.GitHubURL,
		"author_name":        s.cfg.AuthorName,
		"environment":        s.cfg.Environment,
		"rate_policies": map[string]any{
			"create_link": map[string]any{
				"limit":          s.writePolicy.Limit,
				"window_seconds": int(s.writePolicy.Window.Seconds()),
			},
			"redirect": map[string]any{
				"limit":          s.redirectPolicy.Limit,
				"window_seconds": int(s.redirectPolicy.Window.Seconds()),
			},
			"burst_probe": map[string]any{
				"limit":          s.probePolicy.Limit,
				"window_seconds": int(s.probePolicy.Window.Seconds()),
			},
		},
	})
}

// HandleEvents streams live click events over Server-Sent Events (SSE).
func (s *Server) HandleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.broker.Subscribe()
	defer unsub()

	// Send initial connection event so UI updates status immediately.
	fmt.Fprintf(w, "event: ready\ndata: {\"status\":\"connected\"}\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: click\ndata: %s\n\n", b)
			flusher.Flush()
		case <-heartbeat.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// HandleRateLimitStatus peeks at the caller's live Redis sliding-window counters.
func (s *Server) HandleRateLimitStatus(w http.ResponseWriter, r *http.Request) {
	clientID := middleware.ClientIP(r, s.cfg.TrustProxyHeaders)
	if demo := strings.TrimSpace(r.Header.Get("X-Demo-Client")); demo != "" && len(demo) <= 32 {
		clientID = "demo:" + demo
	}
	if s.limiter == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	writeDec, _ := s.limiter.Peek(r.Context(), s.writePolicy, clientID)
	redDec, _ := s.limiter.Peek(r.Context(), s.redirectPolicy, clientID)
	probeDec, _ := s.limiter.Peek(r.Context(), s.probePolicy, clientID)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     s.cfg.RateLimitEnabled,
		"client":      clientID,
		"create_link": writeDec,
		"redirect":    redDec,
		"burst_probe": probeDec,
	})
}

// HandleRateLimitProbe is a rate-limited endpoint (10 req / 15s) powering the
// dashboard's interactive Burst Test demo so users can observe HTTP 429 live.
func (s *Server) HandleRateLimitProbe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"policy":    s.probePolicy.Name,
		"limit":     w.Header().Get("X-RateLimit-Limit"),
		"remaining": w.Header().Get("X-RateLimit-Remaining"),
		"reset_at":  w.Header().Get("X-RateLimit-Reset"),
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// HandleRateLimitReset clears the caller's burst_probe sliding window.
func (s *Server) HandleRateLimitReset(w http.ResponseWriter, r *http.Request) {
	clientID := middleware.ClientIP(r, s.cfg.TrustProxyHeaders)
	if demo := strings.TrimSpace(r.Header.Get("X-Demo-Client")); demo != "" && len(demo) <= 32 {
		clientID = "demo:" + demo
	}
	if s.limiter != nil {
		_ = s.limiter.Reset(r.Context(), s.probePolicy, clientID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"reset": true, "policy": s.probePolicy.Name})
}

// HandleHealthz is a lightweight Kubernetes/Docker liveness probe.
func (s *Server) HandleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(s.startTime).Seconds()),
	})
}

// HandleReadyz verifies PostgreSQL and Redis readiness.
func (s *Server) HandleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	dbKey := s.cfg.StorageBackend
	if dbKey == "" {
		dbKey = "postgres"
	}
	cacheKey := s.cfg.CacheBackend
	if cacheKey == "" {
		cacheKey = "redis"
	}
	status := map[string]string{
		dbKey:    "ok",
		cacheKey: "ok",
	}
	code := http.StatusOK
	if err := s.repo.Ping(ctx); err != nil {
		status[dbKey] = err.Error()
		code = http.StatusServiceUnavailable
	}
	if s.redis != nil {
		if err := s.redis.Ping(ctx).Err(); err != nil {
			status[cacheKey] = err.Error()
			code = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, code, map[string]any{
		"status": map[bool]string{true: "ready", false: "degraded"}[code == http.StatusOK],
		"checks": status,
	})
}

// HandleMetrics serves Prometheus-format operational counters.
func (s *Server) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(s.metrics.PrometheusText()))
}

func (s *Server) buildShortURL(r *http.Request, code string) string {
	// Respect explicit non-localhost BASE_URL in production, otherwise mirror incoming host/proto.
	if s.cfg.BaseURL != "" && !strings.Contains(s.cfg.BaseURL, "localhost") && s.cfg.Environment == "production" {
		return s.cfg.BaseURL + "/" + code
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host + "/" + code
	}
	return s.cfg.BaseURL + "/" + code
}

func parseExpiry(raw string) (*time.Time, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "never" {
		return nil, nil
	}
	var dur time.Duration
	switch raw {
	case "1h":
		dur = time.Hour
	case "24h", "1d":
		dur = 24 * time.Hour
	case "7d":
		dur = 7 * 24 * time.Hour
	case "30d":
		dur = 30 * 24 * time.Hour
	default:
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			return nil, fmt.Errorf("invalid expires_in value %q (use 1h, 24h, 7d, 30d, or never)", raw)
		}
		dur = parsed
	}
	t := time.Now().UTC().Add(dur)
	return &t, nil
}

func normalizeRange(rng string) string {
	switch strings.ToLower(strings.TrimSpace(rng)) {
	case "1h":
		return "1h"
	case "7d":
		return "7d"
	default:
		return "24h"
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

var demoSeedCodes = map[string]struct{}{
	"redis-gh": {},
	"go-guide": {},
	"pg-index": {},
}

var demoSeedURLs = map[string]struct{}{
	"https://github.com/redis/redis":                       {},
	"https://go.dev/doc/effective_go":                      {},
	"https://www.postgresql.org/docs/current/indexes.html": {},
	"https://docs.github.com/en/actions":                   {},
	"https://kubernetes.io/docs/concepts/overview/":        {},
}

func (s *Server) isDemoLink(link *store.Link) bool {
	if link == nil {
		return false
	}
	if link.IsDemo {
		return true
	}
	if _, ok := demoSeedCodes[link.ShortCode]; ok {
		return true
	}
	if s.cfg.SeedDemoData {
		if _, ok := demoSeedURLs[link.OriginalURL]; ok {
			return true
		}
	}
	return false
}
