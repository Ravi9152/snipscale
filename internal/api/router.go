package api

import (
	"io/fs"
	"net/http"

	"github.com/snipscale/snipscale/internal/middleware"
)

// Router builds the HTTP handler tree with per-route sliding-window policies
// and embedded static dashboard assets.
func (s *Server) Router(staticFS fs.FS) http.Handler {
	mux := http.NewServeMux()

	rl := func(polName string, h http.HandlerFunc) http.Handler {
		pol := s.analyticsPol
		switch polName {
		case "write":
			pol = s.writePolicy
		case "redirect":
			pol = s.redirectPolicy
		case "probe":
			pol = s.probePolicy
		}
		return middleware.RateLimit(
			s.cfg.RateLimitEnabled,
			s.limiter,
			pol,
			s.cfg.TrustProxyHeaders,
			s.metrics,
			s.logger,
		)(h)
	}

	// Operational endpoints (never rate-limited so scrapers/probes stay reliable).
	// /livez is exposed alongside /healthz because Cloud Run reserves /healthz.
	mux.HandleFunc("GET /healthz", s.HandleHealthz)
	mux.HandleFunc("GET /livez", s.HandleHealthz)
	mux.HandleFunc("GET /readyz", s.HandleReadyz)
	mux.HandleFunc("GET /metrics", s.HandleMetrics)

	// REST API
	mux.Handle("POST /api/v1/links", rl("write", s.HandleCreateLink))
	mux.Handle("GET /api/v1/links", rl("analytics", s.HandleListLinks))
	mux.Handle("GET /api/v1/links/{code}", rl("analytics", s.HandleGetLink))
	mux.Handle("DELETE /api/v1/links/{code}", rl("write", s.HandleDeleteLink))
	mux.Handle("GET /api/v1/links/{code}/analytics", rl("analytics", s.HandleLinkAnalytics))
	mux.HandleFunc("GET /api/v1/meta", s.HandleMeta)
	mux.Handle("GET /api/v1/overview", rl("analytics", s.HandleOverview))
	mux.HandleFunc("GET /api/v1/events", s.HandleEvents)

	// Rate-limiter inspection & interactive Burst Test endpoints
	mux.HandleFunc("GET /api/v1/ratelimit/status", s.HandleRateLimitStatus)
	mux.Handle("POST /api/v1/ratelimit/probe", rl("probe", s.HandleRateLimitProbe))
	mux.HandleFunc("POST /api/v1/ratelimit/reset", s.HandleRateLimitReset)

	// Dashboard static assets (embedded via //go:embed)
	fileServer := http.FileServer(http.FS(staticFS))
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", fileServer))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(staticFS, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	// Hot redirect path
	mux.Handle("GET /{code}", rl("redirect", s.HandleRedirect))

	// Global middleware stack (outermost first)
	var handler http.Handler = mux
	handler = middleware.CORS(s.cfg.CORSOrigins)(handler)
	handler = middleware.SecurityHeaders(handler)
	handler = middleware.Logger(s.logger, s.metrics)(handler)
	handler = middleware.Recover(s.logger)(handler)
	handler = middleware.RequestID(handler)
	return handler
}
