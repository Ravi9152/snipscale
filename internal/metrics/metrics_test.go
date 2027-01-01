package metrics

import (
	"strings"
	"testing"
)

func TestRegistrySnapshotAndPrometheusText(t *testing.T) {
	reg := NewRegistry()
	reg.CacheHitsTotal.Add(8)
	reg.CacheNegativeHits.Add(1)
	reg.CacheMissesTotal.Add(1)
	reg.LinksCreatedTotal.Add(5)
	reg.RateLimitBlocked.Add(3)
	reg.RecordHTTP(200, 1500)
	reg.RecordHTTP(429, 500)
	reg.RecordHTTP(500, 4000)

	snap := reg.Snapshot()
	if snap.CacheHitRatio != 90.0 {
		t.Fatalf("CacheHitRatio = %.2f, want 90.00", snap.CacheHitRatio)
	}
	if snap.AvgLatencyMS != 2.0 {
		t.Fatalf("AvgLatencyMS = %.2f, want 2.00", snap.AvgLatencyMS)
	}
	if snap.HTTPErrorsTotal != 1 || snap.HTTPRequestsTotal != 3 {
		t.Fatalf("unexpected HTTP counters: %+v", snap)
	}

	out := reg.PrometheusText()
	for _, needle := range []string{
		"snipscale_cache_hit_ratio_percent 90.00",
		"snipscale_links_created_total 5",
		"snipscale_ratelimit_blocked_total 3",
		`snipscale_http_responses_by_status{code="429"} 1`,
	} {
		if !strings.Contains(out, needle) {
			t.Errorf("Prometheus output missing %q:\n%s", needle, out)
		}
	}
}
