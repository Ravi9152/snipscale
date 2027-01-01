package store

import (
	"context"
	"errors"
	"time"
)

var (
	ErrNotFound      = errors.New("link not found")
	ErrAlreadyExists = errors.New("short code already exists")
	ErrExpired       = errors.New("link has expired")
)

// Link represents a shortened URL record persisted in PostgreSQL.
type Link struct {
	ID          int64      `json:"id"`
	ShortCode   string     `json:"short_code"`
	OriginalURL string     `json:"original_url"`
	IsCustom    bool       `json:"is_custom"`
	IsDemo      bool       `json:"is_demo,omitempty"`
	ClickCount  int64      `json:"click_count"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	ShortURL    string     `json:"short_url,omitempty"`
	Expired     bool       `json:"expired"`
}

// ClickEvent captures a single redirect hit processed asynchronously.
type ClickEvent struct {
	ShortCode  string    `json:"short_code"`
	ClickedAt  time.Time `json:"clicked_at"`
	IPHash     string    `json:"ip_hash"`
	Referrer   string    `json:"referrer"`
	DeviceType string    `json:"device_type"`
	Browser    string    `json:"browser"`
	OS         string    `json:"os"`
	CacheHit   bool      `json:"cache_hit"`
}

// TimeBucket represents click volume inside a time slice.
type TimeBucket struct {
	Bucket time.Time `json:"bucket"`
	Clicks int64     `json:"clicks"`
}

// BreakdownItem represents a category count (device, browser, referrer, OS).
type BreakdownItem struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// AnalyticsSummary aggregates clicks for either a single link or all links.
type AnalyticsSummary struct {
	Scope          string          `json:"scope"`
	Range          string          `json:"range"`
	TotalClicks    int64           `json:"total_clicks"`
	UniqueVisitors int64           `json:"unique_visitors"`
	CacheHitPct    float64         `json:"cache_hit_pct"`
	Series         []TimeBucket    `json:"series"`
	Devices        []BreakdownItem `json:"devices"`
	Browsers       []BreakdownItem `json:"browsers"`
	Referrers      []BreakdownItem `json:"referrers"`
	RecentClicks   []ClickEvent    `json:"recent_clicks"`
}

// OverviewStats aggregates top-level metrics for the dashboard home view.
type OverviewStats struct {
	TotalLinks     int64           `json:"total_links"`
	TotalClicks    int64           `json:"total_clicks"`
	UniqueVisitors int64           `json:"unique_visitors"`
	TopLinks       []Link          `json:"top_links"`
	Series         []TimeBucket    `json:"series"`
	Devices        []BreakdownItem `json:"devices"`
	Browsers       []BreakdownItem `json:"browsers"`
	Referrers      []BreakdownItem `json:"referrers"`
	RecentClicks   []ClickEvent    `json:"recent_clicks"`
}

// Repository defines persistence operations for links and click analytics.
type Repository interface {
	NextLinkID(ctx context.Context) (int64, error)
	CreateLink(ctx context.Context, link *Link) error
	GetLink(ctx context.Context, code string) (*Link, error)
	ListLinks(ctx context.Context, query string, limit, offset int) ([]Link, int64, error)
	DeleteLink(ctx context.Context, code string) error
	InsertClickBatch(ctx context.Context, events []ClickEvent) error
	GetLinkAnalytics(ctx context.Context, code string, rng string) (*AnalyticsSummary, error)
	GetOverview(ctx context.Context, rng string) (*OverviewStats, error)
	Ping(ctx context.Context) error
	Close()
}
