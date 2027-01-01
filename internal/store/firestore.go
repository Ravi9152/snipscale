package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FirestoreStore implements Repository backed by Google Cloud Firestore
// (including named Firestore Enterprise databases on Starter Tier).
type FirestoreStore struct {
	client *firestore.Client
}

type fsLinkDoc struct {
	ID          int64      `firestore:"id"`
	ShortCode   string     `firestore:"short_code"`
	OriginalURL string     `firestore:"original_url"`
	IsCustom    bool       `firestore:"is_custom"`
	ClickCount  int64      `firestore:"click_count"`
	CreatedAt   time.Time  `firestore:"created_at"`
	ExpiresAt   *time.Time `firestore:"expires_at,omitempty"`
}

type fsClickDoc struct {
	ShortCode  string    `firestore:"short_code"`
	ClickedAt  time.Time `firestore:"clicked_at"`
	IPHash     string    `firestore:"ip_hash"`
	Referrer   string    `firestore:"referrer"`
	DeviceType string    `firestore:"device_type"`
	Browser    string    `firestore:"browser"`
	OS         string    `firestore:"os"`
	CacheHit   bool      `firestore:"cache_hit"`
}

// NewFirestore connects to a named Firestore database using Application Default Credentials.
func NewFirestore(ctx context.Context, projectID, databaseID string) (*FirestoreStore, error) {
	if projectID == "" {
		return nil, fmt.Errorf("firestore project ID is required")
	}
	if databaseID == "" {
		databaseID = "(default)"
	}
	client, err := firestore.NewClientWithDatabase(ctx, projectID, databaseID)
	if err != nil {
		return nil, fmt.Errorf("create firestore client: %w", err)
	}
	s := &FirestoreStore{client: client}
	if err := s.Ping(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping firestore: %w", err)
	}
	return s, nil
}

// NextLinkID transactionally allocates the next monotonic ID starting at 100001.
func (s *FirestoreStore) NextLinkID(ctx context.Context) (int64, error) {
	ref := s.client.Collection("meta").Doc("counter")
	var nextID int64
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		doc, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				nextID = 100001
				return tx.Set(ref, map[string]any{"value": nextID})
			}
			return err
		}
		v, err := doc.DataAt("value")
		if err != nil {
			nextID = 100001
		} else {
			switch n := v.(type) {
			case int64:
				nextID = n + 1
			case float64:
				nextID = int64(n) + 1
			default:
				nextID = 100001
			}
		}
		return tx.Set(ref, map[string]any{"value": nextID})
	})
	return nextID, err
}

// CreateLink atomically creates a link document keyed by short_code.
func (s *FirestoreStore) CreateLink(ctx context.Context, link *Link) error {
	now := time.Now().UTC()
	if link.CreatedAt.IsZero() {
		link.CreatedAt = now
	}
	doc := fsLinkDoc{
		ID:          link.ID,
		ShortCode:   link.ShortCode,
		OriginalURL: link.OriginalURL,
		IsCustom:    link.IsCustom,
		ClickCount:  link.ClickCount,
		CreatedAt:   link.CreatedAt,
		ExpiresAt:   link.ExpiresAt,
	}
	_, err := s.client.Collection("links").Doc(link.ShortCode).Create(ctx, doc)
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return ErrAlreadyExists
		}
		return err
	}
	return nil
}

// GetLink retrieves a single link by short_code.
func (s *FirestoreStore) GetLink(ctx context.Context, code string) (*Link, error) {
	snap, err := s.client.Collection("links").Doc(code).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d fsLinkDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	return &Link{
		ID:          d.ID,
		ShortCode:   d.ShortCode,
		OriginalURL: d.OriginalURL,
		IsCustom:    d.IsCustom,
		ClickCount:  d.ClickCount,
		CreatedAt:   d.CreatedAt,
		ExpiresAt:   d.ExpiresAt,
		Expired:     d.ExpiresAt != nil && time.Now().After(*d.ExpiresAt),
	}, nil
}

// ListLinks fetches links ordered by created_at DESC with optional substring filter.
func (s *FirestoreStore) ListLinks(ctx context.Context, query string, limit, offset int) ([]Link, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}

	all, err := s.fetchAllLinks(ctx)
	if err != nil {
		return nil, 0, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	filtered := make([]Link, 0, len(all))
	for _, l := range all {
		if q == "" || strings.Contains(strings.ToLower(l.ShortCode), q) || strings.Contains(strings.ToLower(l.OriginalURL), q) {
			filtered = append(filtered, l)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].CreatedAt.After(filtered[j].CreatedAt)
	})

	total := int64(len(filtered))
	if offset >= len(filtered) {
		return []Link{}, total, nil
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[offset:end], total, nil
}

// DeleteLink deletes the link document and removes associated recent click events.
func (s *FirestoreStore) DeleteLink(ctx context.Context, code string) error {
	ref := s.client.Collection("links").Doc(code)
	_, err := ref.Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return ErrNotFound
		}
		return err
	}
	if _, err := ref.Delete(ctx); err != nil {
		return err
	}

	// Best-effort cleanup of click events referencing this code.
	iter := s.client.Collection("click_events").Where("short_code", "==", code).Documents(ctx)
	defer iter.Stop()
	bw := s.client.BulkWriter(ctx)
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			break
		}
		_, _ = bw.Delete(doc.Ref)
	}
	bw.End()
	return nil
}

// InsertClickBatch appends click events and atomically increments link click counters.
func (s *FirestoreStore) InsertClickBatch(ctx context.Context, events []ClickEvent) error {
	if len(events) == 0 {
		return nil
	}

	counts := make(map[string]int64, len(events))
	bw := s.client.BulkWriter(ctx)
	for _, ev := range events {
		counts[ev.ShortCode]++
		ref := s.client.Collection("click_events").NewDoc()
		_, _ = bw.Set(ref, fsClickDoc{
			ShortCode:  ev.ShortCode,
			ClickedAt:  ev.ClickedAt.UTC(),
			IPHash:     ev.IPHash,
			Referrer:   ev.Referrer,
			DeviceType: ev.DeviceType,
			Browser:    ev.Browser,
			OS:         ev.OS,
			CacheHit:   ev.CacheHit,
		})
	}
	for code, delta := range counts {
		ref := s.client.Collection("links").Doc(code)
		_, _ = bw.Update(ref, []firestore.Update{
			{Path: "click_count", Value: firestore.Increment(delta)},
		})
	}
	bw.End()
	return nil
}

// GetLinkAnalytics aggregates time-series and category breakdowns for a single link.
func (s *FirestoreStore) GetLinkAnalytics(ctx context.Context, code string, rng string) (*AnalyticsSummary, error) {
	if _, err := s.GetLink(ctx, code); err != nil {
		return nil, err
	}
	spec := fsResolveRange(rng)
	cutoff := time.Now().UTC().Add(-spec.window)

	// Single-field equality query requires no composite index in Firestore.
	iter := s.client.Collection("click_events").Where("short_code", "==", code).Documents(ctx)
	defer iter.Stop()

	events := make([]ClickEvent, 0, 64)
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsClickDoc
		if err := doc.DataTo(&d); err != nil {
			continue
		}
		if !d.ClickedAt.Before(cutoff) {
			events = append(events, ClickEvent{
				ShortCode:  d.ShortCode,
				ClickedAt:  d.ClickedAt,
				IPHash:     d.IPHash,
				Referrer:   d.Referrer,
				DeviceType: d.DeviceType,
				Browser:    d.Browser,
				OS:         d.OS,
				CacheHit:   d.CacheHit,
			})
		}
	}

	sort.Slice(events, func(i, j int) bool {
		return events[i].ClickedAt.After(events[j].ClickedAt)
	})

	unique := make(map[string]struct{})
	var cacheHits int64
	for _, ev := range events {
		unique[ev.IPHash] = struct{}{}
		if ev.CacheHit {
			cacheHits++
		}
	}
	var hitPct float64
	if len(events) > 0 {
		hitPct = float64(cacheHits) / float64(len(events)) * 100
	}

	recent := events
	if len(recent) > 20 {
		recent = recent[:20]
	}

	return &AnalyticsSummary{
		Scope:          code,
		Range:          spec.name,
		TotalClicks:    int64(len(events)),
		UniqueVisitors: int64(len(unique)),
		CacheHitPct:    hitPct,
		Series:         buildSeries(events, spec),
		Devices:        buildBreakdown(events, func(e ClickEvent) string { return e.DeviceType }, 6),
		Browsers:       buildBreakdown(events, func(e ClickEvent) string { return e.Browser }, 6),
		Referrers:      buildBreakdown(events, func(e ClickEvent) string { return e.Referrer }, 6),
		RecentClicks:   recent,
	}, nil
}

// GetOverview aggregates dashboard KPIs, top links, time-series, and recent clicks.
func (s *FirestoreStore) GetOverview(ctx context.Context, rng string) (*OverviewStats, error) {
	spec := fsResolveRange(rng)
	cutoff := time.Now().UTC().Add(-spec.window)

	links, err := s.fetchAllLinks(ctx)
	if err != nil {
		return nil, err
	}
	var totalClicks int64
	for _, l := range links {
		totalClicks += l.ClickCount
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].ClickCount != links[j].ClickCount {
			return links[i].ClickCount > links[j].ClickCount
		}
		return links[i].CreatedAt.After(links[j].CreatedAt)
	})
	top := links
	if len(top) > 8 {
		top = top[:8]
	}

	// Single-field range query requires no composite index in Firestore.
	iter := s.client.Collection("click_events").Where("clicked_at", ">=", cutoff).Documents(ctx)
	defer iter.Stop()

	events := make([]ClickEvent, 0, 128)
	unique := make(map[string]struct{})
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsClickDoc
		if err := doc.DataTo(&d); err != nil {
			continue
		}
		unique[d.IPHash] = struct{}{}
		events = append(events, ClickEvent{
			ShortCode:  d.ShortCode,
			ClickedAt:  d.ClickedAt,
			IPHash:     d.IPHash,
			Referrer:   d.Referrer,
			DeviceType: d.DeviceType,
			Browser:    d.Browser,
			OS:         d.OS,
			CacheHit:   d.CacheHit,
		})
	}
	sort.Slice(events, func(i, j int) bool {
		return events[i].ClickedAt.After(events[j].ClickedAt)
	})

	recent := events
	if len(recent) > 25 {
		recent = recent[:25]
	}

	return &OverviewStats{
		TotalLinks:     int64(len(links)),
		TotalClicks:    totalClicks,
		UniqueVisitors: int64(len(unique)),
		TopLinks:       top,
		Series:         buildSeries(events, spec),
		Devices:        buildBreakdown(events, func(e ClickEvent) string { return e.DeviceType }, 6),
		Browsers:       buildBreakdown(events, func(e ClickEvent) string { return e.Browser }, 6),
		Referrers:      buildBreakdown(events, func(e ClickEvent) string { return e.Referrer }, 6),
		RecentClicks:   recent,
	}, nil
}

// Ping verifies live connectivity to Firestore Enterprise.
func (s *FirestoreStore) Ping(ctx context.Context) error {
	_, err := s.client.Collection("meta").Doc("counter").Get(ctx)
	if err != nil && status.Code(err) != codes.NotFound {
		return err
	}
	return nil
}

// Close closes the underlying Firestore gRPC client.
func (s *FirestoreStore) Close() {
	_ = s.client.Close()
}

func (s *FirestoreStore) fetchAllLinks(ctx context.Context) ([]Link, error) {
	iter := s.client.Collection("links").Documents(ctx)
	defer iter.Stop()
	now := time.Now()
	out := make([]Link, 0, 32)
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsLinkDoc
		if err := doc.DataTo(&d); err != nil {
			continue
		}
		out = append(out, Link{
			ID:          d.ID,
			ShortCode:   d.ShortCode,
			OriginalURL: d.OriginalURL,
			IsCustom:    d.IsCustom,
			ClickCount:  d.ClickCount,
			CreatedAt:   d.CreatedAt,
			ExpiresAt:   d.ExpiresAt,
			Expired:     d.ExpiresAt != nil && now.After(*d.ExpiresAt),
		})
	}
	return out, nil
}

type fsRange struct {
	name    string
	window  time.Duration
	step    time.Duration
	buckets int
}

func fsResolveRange(rng string) fsRange {
	switch strings.ToLower(strings.TrimSpace(rng)) {
	case "1h":
		return fsRange{name: "1h", window: time.Hour, step: 5 * time.Minute, buckets: 12}
	case "7d":
		return fsRange{name: "7d", window: 7 * 24 * time.Hour, step: 24 * time.Hour, buckets: 7}
	default:
		return fsRange{name: "24h", window: 24 * time.Hour, step: time.Hour, buckets: 24}
	}
}

func buildSeries(events []ClickEvent, spec fsRange) []TimeBucket {
	now := time.Now().UTC().Truncate(spec.step)
	start := now.Add(-time.Duration(spec.buckets-1) * spec.step)
	counts := make(map[int64]int64, spec.buckets)
	for _, ev := range events {
		b := ev.ClickedAt.UTC().Truncate(spec.step).Unix()
		counts[b]++
	}
	out := make([]TimeBucket, 0, spec.buckets)
	for i := 0; i < spec.buckets; i++ {
		t := start.Add(time.Duration(i) * spec.step)
		out = append(out, TimeBucket{
			Bucket: t,
			Clicks: counts[t.Unix()],
		})
	}
	return out
}

func buildBreakdown(events []ClickEvent, field func(ClickEvent) string, limit int) []BreakdownItem {
	counts := make(map[string]int64)
	for _, ev := range events {
		label := field(ev)
		if label == "" {
			label = "Unknown"
		}
		counts[label]++
	}
	out := make([]BreakdownItem, 0, len(counts))
	for k, v := range counts {
		out = append(out, BreakdownItem{Label: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
