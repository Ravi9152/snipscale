package store

import (
	"testing"
	"time"
)

func TestFirestoreResolveRange(t *testing.T) {
	if s := fsResolveRange("1h"); s.buckets != 12 || s.name != "1h" {
		t.Fatalf("unexpected 1h spec: %+v", s)
	}
	if s := fsResolveRange("7d"); s.buckets != 7 || s.name != "7d" {
		t.Fatalf("unexpected 7d spec: %+v", s)
	}
	if s := fsResolveRange("invalid"); s.buckets != 24 || s.name != "24h" {
		t.Fatalf("expected default 24h spec, got %+v", s)
	}
}

func TestBuildSeriesAndBreakdown(t *testing.T) {
	now := time.Now().UTC()
	events := []ClickEvent{
		{ShortCode: "abc", ClickedAt: now.Add(-5 * time.Minute), DeviceType: "Desktop", Browser: "Chrome"},
		{ShortCode: "abc", ClickedAt: now.Add(-10 * time.Minute), DeviceType: "Desktop", Browser: "Firefox"},
		{ShortCode: "abc", ClickedAt: now.Add(-2 * time.Hour), DeviceType: "Mobile", Browser: "Safari"},
	}

	series := buildSeries(events, fsResolveRange("24h"))
	if len(series) != 24 {
		t.Fatalf("expected 24 buckets, got %d", len(series))
	}
	var sum int64
	for _, b := range series {
		sum += b.Clicks
	}
	if sum != 3 {
		t.Fatalf("expected total bucket sum 3, got %d", sum)
	}

	devices := buildBreakdown(events, func(e ClickEvent) string { return e.DeviceType }, 2)
	if len(devices) != 2 || devices[0].Label != "Desktop" || devices[0].Count != 2 {
		t.Fatalf("unexpected device breakdown: %+v", devices)
	}
}

func TestFirestoreCacheTTLServeAndStaleLookup(t *testing.T) {
	s := &FirestoreStore{
		linksCache: []Link{
			{ShortCode: "demo1", OriginalURL: "https://go.dev", ClickCount: 42},
		},
		linksLoadedAt: time.Now(),
	}

	// Served directly from cache without hitting nil Firestore client
	got, err := s.GetLink(t.Context(), "demo1")
	if err != nil || got.OriginalURL != "https://go.dev" || got.ClickCount != 42 {
		t.Fatalf("expected cached link, got %+v err=%v", got, err)
	}

	links, total, err := s.ListLinks(t.Context(), "demo", 10, 0)
	if err != nil || total != 1 || len(links) != 1 {
		t.Fatalf("expected 1 cached link from ListLinks, got total=%d len=%d err=%v", total, len(links), err)
	}
}
