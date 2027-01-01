package metrics

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds lock-free operational metrics exposed at /metrics (Prometheus
// text exposition format) and summarized on the Live Analytics Dashboard.
type Registry struct {
	HTTPRequestsTotal  atomic.Uint64
	HTTPErrorsTotal    atomic.Uint64
	LinksCreatedTotal  atomic.Uint64
	LinksDeletedTotal  atomic.Uint64
	RedirectsTotal     atomic.Uint64
	CacheHitsTotal     atomic.Uint64
	CacheMissesTotal   atomic.Uint64
	CacheNegativeHits  atomic.Uint64
	CacheErrorsTotal   atomic.Uint64
	RateLimitAllowed   atomic.Uint64
	RateLimitBlocked   atomic.Uint64
	AnalyticsEnqueued  atomic.Uint64
	AnalyticsFlushed   atomic.Uint64
	AnalyticsDropped   atomic.Uint64
	AnalyticsFlushErrs atomic.Uint64
	RequestDurationUS  atomic.Uint64
	RequestDurationCnt atomic.Uint64

	mu       sync.RWMutex
	byStatus map[string]uint64
}

// NewRegistry returns an initialized metrics registry.
func NewRegistry() *Registry {
	return &Registry{
		byStatus: make(map[string]uint64),
	}
}

// RecordHTTP records a completed HTTP request status and latency.
func (r *Registry) RecordHTTP(statusCode int, durationUS uint64) {
	r.HTTPRequestsTotal.Add(1)
	if statusCode >= 500 {
		r.HTTPErrorsTotal.Add(1)
	}
	r.RequestDurationUS.Add(durationUS)
	r.RequestDurationCnt.Add(1)

	bucket := fmt.Sprintf("%d", statusCode)
	r.mu.Lock()
	r.byStatus[bucket]++
	r.mu.Unlock()
}

// CacheHitRatio returns the percentage of cache lookups served from Redis (0..100).
func (r *Registry) CacheHitRatio() float64 {
	hits := r.CacheHitsTotal.Load() + r.CacheNegativeHits.Load()
	misses := r.CacheMissesTotal.Load()
	total := hits + misses
	if total == 0 {
		return 0
	}
	return float64(hits) / float64(total) * 100
}

// AvgLatencyMS returns mean HTTP latency in milliseconds.
func (r *Registry) AvgLatencyMS() float64 {
	cnt := r.RequestDurationCnt.Load()
	if cnt == 0 {
		return 0
	}
	return float64(r.RequestDurationUS.Load()) / float64(cnt) / 1000.0
}

// Snapshot returns a JSON-friendly snapshot for the dashboard overview endpoint.
type Snapshot struct {
	HTTPRequestsTotal uint64  `json:"http_requests_total"`
	HTTPErrorsTotal   uint64  `json:"http_errors_total"`
	LinksCreatedTotal uint64  `json:"links_created_total"`
	RedirectsTotal    uint64  `json:"redirects_total"`
	CacheHits         uint64  `json:"cache_hits"`
	CacheMisses       uint64  `json:"cache_misses"`
	CacheNegativeHits uint64  `json:"cache_negative_hits"`
	CacheHitRatio     float64 `json:"cache_hit_ratio"`
	RateLimitAllowed  uint64  `json:"rate_limit_allowed"`
	RateLimitBlocked  uint64  `json:"rate_limit_blocked"`
	AnalyticsEnqueued uint64  `json:"analytics_enqueued"`
	AnalyticsFlushed  uint64  `json:"analytics_flushed"`
	AnalyticsDropped  uint64  `json:"analytics_dropped"`
	AvgLatencyMS      float64 `json:"avg_latency_ms"`
}

// Snapshot returns an atomic point-in-time view of runtime metrics.
func (r *Registry) Snapshot() Snapshot {
	return Snapshot{
		HTTPRequestsTotal: r.HTTPRequestsTotal.Load(),
		HTTPErrorsTotal:   r.HTTPErrorsTotal.Load(),
		LinksCreatedTotal: r.LinksCreatedTotal.Load(),
		RedirectsTotal:    r.RedirectsTotal.Load(),
		CacheHits:         r.CacheHitsTotal.Load(),
		CacheMisses:       r.CacheMissesTotal.Load(),
		CacheNegativeHits: r.CacheNegativeHits.Load(),
		CacheHitRatio:     r.CacheHitRatio(),
		RateLimitAllowed:  r.RateLimitAllowed.Load(),
		RateLimitBlocked:  r.RateLimitBlocked.Load(),
		AnalyticsEnqueued: r.AnalyticsEnqueued.Load(),
		AnalyticsFlushed:  r.AnalyticsFlushed.Load(),
		AnalyticsDropped:  r.AnalyticsDropped.Load(),
		AvgLatencyMS:      r.AvgLatencyMS(),
	}
}

// PrometheusText renders metrics in standard Prometheus text exposition format (0.0.4).
func (r *Registry) PrometheusText() string {
	var b strings.Builder
	writeCounter := func(name, help string, val uint64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, val)
	}

	writeCounter("snipscale_http_requests_total", "Total HTTP requests processed.", r.HTTPRequestsTotal.Load())
	writeCounter("snipscale_http_errors_total", "Total HTTP 5xx responses.", r.HTTPErrorsTotal.Load())
	writeCounter("snipscale_links_created_total", "Total short links created.", r.LinksCreatedTotal.Load())
	writeCounter("snipscale_links_deleted_total", "Total short links deleted.", r.LinksDeletedTotal.Load())
	writeCounter("snipscale_redirects_total", "Total short URL redirects served.", r.RedirectsTotal.Load())
	writeCounter("snipscale_cache_hits_total", "Total Redis positive cache hits.", r.CacheHitsTotal.Load())
	writeCounter("snipscale_cache_negative_hits_total", "Total Redis negative cache hits (404 protection).", r.CacheNegativeHits.Load())
	writeCounter("snipscale_cache_misses_total", "Total Redis cache misses falling back to PostgreSQL.", r.CacheMissesTotal.Load())
	writeCounter("snipscale_cache_errors_total", "Total Redis cache operation errors.", r.CacheErrorsTotal.Load())
	writeCounter("snipscale_ratelimit_allowed_total", "Total requests allowed by sliding-window rate limiter.", r.RateLimitAllowed.Load())
	writeCounter("snipscale_ratelimit_blocked_total", "Total requests throttled with HTTP 429.", r.RateLimitBlocked.Load())
	writeCounter("snipscale_analytics_enqueued_total", "Total click events enqueued asynchronously.", r.AnalyticsEnqueued.Load())
	writeCounter("snipscale_analytics_flushed_total", "Total click events batch-inserted to PostgreSQL.", r.AnalyticsFlushed.Load())
	writeCounter("snipscale_analytics_dropped_total", "Total click events dropped due to full buffer.", r.AnalyticsDropped.Load())
	writeCounter("snipscale_analytics_flush_errors_total", "Total analytics batch flush failures.", r.AnalyticsFlushErrs.Load())

	fmt.Fprintf(&b, "# HELP snipscale_cache_hit_ratio_percent Percentage of lookups served from Redis.\n# TYPE snipscale_cache_hit_ratio_percent gauge\nsnipscale_cache_hit_ratio_percent %.2f\n", r.CacheHitRatio())
	fmt.Fprintf(&b, "# HELP snipscale_http_request_duration_us_sum Cumulative HTTP request duration in microseconds.\n# TYPE snipscale_http_request_duration_us_sum counter\nsnipscale_http_request_duration_us_sum %d\n", r.RequestDurationUS.Load())
	fmt.Fprintf(&b, "# HELP snipscale_http_request_duration_us_count Number of timed HTTP requests.\n# TYPE snipscale_http_request_duration_us_count counter\nsnipscale_http_request_duration_us_count %d\n", r.RequestDurationCnt.Load())

	r.mu.RLock()
	codes := make([]string, 0, len(r.byStatus))
	for k := range r.byStatus {
		codes = append(codes, k)
	}
	sort.Strings(codes)
	if len(codes) > 0 {
		b.WriteString("# HELP snipscale_http_responses_by_status HTTP responses grouped by status code.\n# TYPE snipscale_http_responses_by_status counter\n")
		for _, code := range codes {
			fmt.Fprintf(&b, "snipscale_http_responses_by_status{code=%q} %d\n", code, r.byStatus[code])
		}
	}
	r.mu.RUnlock()

	return b.String()
}
