package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/snipscale/snipscale/internal/analytics"
	"github.com/snipscale/snipscale/internal/base62"
	"github.com/snipscale/snipscale/internal/config"
	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/store"
)

type memStore struct {
	mu    sync.RWMutex
	seq   atomic.Int64
	links map[string]*store.Link
}

func newMemStore() *memStore {
	ms := &memStore{links: make(map[string]*store.Link)}
	ms.seq.Store(100000)
	return ms
}

func (m *memStore) NextLinkID(context.Context) (int64, error) {
	return m.seq.Add(1), nil
}

func (m *memStore) CreateLink(_ context.Context, link *store.Link) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.links[link.ShortCode]; exists {
		return store.ErrAlreadyExists
	}
	if link.ID == 0 {
		link.ID = m.seq.Add(1)
	}
	link.CreatedAt = time.Now().UTC()
	cp := *link
	m.links[link.ShortCode] = &cp
	return nil
}

func (m *memStore) GetLink(_ context.Context, code string) (*store.Link, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	l, ok := m.links[code]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *l
	cp.Expired = cp.ExpiresAt != nil && time.Now().After(*cp.ExpiresAt)
	return &cp, nil
}

func (m *memStore) ListLinks(_ context.Context, query string, limit, _ int) ([]store.Link, int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]store.Link, 0, len(m.links))
	for _, l := range m.links {
		if query == "" || strings.Contains(l.ShortCode, query) || strings.Contains(l.OriginalURL, query) {
			out = append(out, *l)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, int64(len(m.links)), nil
}

func (m *memStore) DeleteLink(_ context.Context, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.links[code]; !ok {
		return store.ErrNotFound
	}
	delete(m.links, code)
	return nil
}

func (m *memStore) InsertClickBatch(_ context.Context, events []store.ClickEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ev := range events {
		if l, ok := m.links[ev.ShortCode]; ok {
			l.ClickCount++
		}
	}
	return nil
}

func (m *memStore) GetLinkAnalytics(_ context.Context, code, rng string) (*store.AnalyticsSummary, error) {
	l, err := m.GetLink(context.Background(), code)
	if err != nil {
		return nil, err
	}
	return &store.AnalyticsSummary{Scope: code, Range: rng, TotalClicks: l.ClickCount}, nil
}

func (m *memStore) GetOverview(_ context.Context, _ string) (*store.OverviewStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &store.OverviewStats{TotalLinks: int64(len(m.links))}, nil
}

func (m *memStore) Ping(context.Context) error { return nil }
func (m *memStore) Close()                     {}

func newTestRouter(t *testing.T) http.Handler {
	t.Helper()
	cfg := &config.Config{
		BaseURL:             "http://localhost:8080",
		Environment:         "test",
		RateLimitEnabled:    false,
		WriteRateLimit:      15,
		WriteRateWindow:     time.Minute,
		RedirectRateLimit:   120,
		RedirectRateWindow:  time.Minute,
		AnalyticsRateLimit:  60,
		AnalyticsRateWindow: time.Minute,
		MaxURLLength:        2048,
		AllowPrivateIPs:     false,
		CORSOrigins:         []string{"*"},
		RedirectCode:        http.StatusFound,
	}
	repo := newMemStore()
	reg := metrics.NewRegistry()
	codec := base62.NewCodec(0x123456789ABCDEF0)
	broker := analytics.NewBroker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(cfg, repo, nil, codec, nil, nil, nil, broker, reg, logger)
	static := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>ok</html>")}}
	return srv.Router(static)
}

func TestValidateURLSecurity(t *testing.T) {
	if _, err := ValidateURL("javascript:alert(1)", 2048, false); err == nil {
		t.Fatal("expected javascript: scheme to be rejected")
	}
	if _, err := ValidateURL("http://127.0.0.1/admin", 2048, false); err == nil {
		t.Fatal("expected loopback IP to be rejected when allowPrivate=false")
	}
	if _, err := ValidateURL("https://user:pass@example.com", 2048, false); err == nil {
		t.Fatal("expected embedded credentials to be rejected")
	}
	got, err := ValidateURL("https://go.dev/doc/", 2048, false)
	if err != nil || got != "https://go.dev/doc/" {
		t.Fatalf("expected valid URL, got %q err=%v", got, err)
	}
}

func TestCreateRedirectDeleteLifecycle(t *testing.T) {
	handler := newTestRouter(t)

	// 1. Create Base62 link
	body := `{"url":"https://github.com/redis/redis","expires_in":"24h"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/links status=%d body=%s", w.Code, w.Body.String())
	}
	var created store.Link
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created link: %v", err)
	}
	if len(created.ShortCode) != base62.CodeLength {
		t.Fatalf("expected 7-char Base62 code, got %q", created.ShortCode)
	}

	// 2. Follow redirect
	req = httptest.NewRequest(http.MethodGet, "/"+created.ShortCode, nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("GET /%s status=%d, want 302", created.ShortCode, w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "https://github.com/redis/redis" {
		t.Fatalf("unexpected Location %q", loc)
	}

	// 3. Duplicate custom alias returns 409 Conflict
	customBody := `{"url":"https://go.dev","custom_alias":"my-go"}`
	req = httptest.NewRequest(http.MethodPost, "/api/v1/links", bytes.NewBufferString(customBody))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("first custom alias failed: %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/links", bytes.NewBufferString(customBody))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate custom alias, got %d", w.Code)
	}

	// 4. Delete link -> subsequent redirect returns 404
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/links/"+created.ShortCode, nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE status=%d, want 204", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/"+created.ShortCode, nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET deleted code status=%d, want 404", w.Code)
	}

	// 5. Health & Prometheus metrics endpoints
	for _, ep := range []string{"/healthz", "/metrics"} {
		req = httptest.NewRequest(http.MethodGet, ep, nil)
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", ep, w.Code)
		}
	}
	if !strings.Contains(w.Body.String(), "snipscale_links_created_total") {
		t.Fatalf("metrics output missing custom counters")
	}
}

func TestProtectedDemoLinkDeleteForbidden(t *testing.T) {
	cfg := &config.Config{
		BaseURL:             "http://localhost:8080",
		Environment:         "production",
		RateLimitEnabled:    false,
		WriteRateLimit:      15,
		WriteRateWindow:     time.Minute,
		RedirectRateLimit:   120,
		RedirectRateWindow:  time.Minute,
		AnalyticsRateLimit:  60,
		AnalyticsRateWindow: time.Minute,
		MaxURLLength:        2048,
		AllowPrivateIPs:     false,
		ProtectDemoLinks:    true,
		SeedDemoData:        true,
		CORSOrigins:         []string{"*"},
		RedirectCode:        http.StatusFound,
	}
	repo := newMemStore()
	reg := metrics.NewRegistry()
	codec := base62.NewCodec(0x123456789ABCDEF0)
	broker := analytics.NewBroker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(cfg, repo, nil, codec, nil, nil, nil, broker, reg, logger)
	static := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>ok</html>")}}
	handler := srv.Router(static)

	// Create protected showcase link
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", bytes.NewBufferString(`{"url":"https://github.com/redis/redis","custom_alias":"redis-gh"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create demo link status=%d", w.Code)
	}

	// Attempt to delete protected demo link -> must return 403 Forbidden
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/links/redis-gh", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for protected demo link delete, got %d (%s)", w.Code, w.Body.String())
	}

	// Create non-demo user link -> delete succeeds with 204
	req = httptest.NewRequest(http.MethodPost, "/api/v1/links", bytes.NewBufferString(`{"url":"https://example.com","custom_alias":"user-link"}`))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create user link status=%d", w.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/links/user-link", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for user link delete, got %d", w.Code)
	}
}
