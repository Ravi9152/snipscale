package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// PostgresStore implements Repository backed by PostgreSQL (pgxpool).
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgres connects to PostgreSQL, verifies health, and applies embedded migrations.
func NewPostgres(ctx context.Context, databaseURL string, maxConns, minConns int32) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = minConns
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	s := &PostgresStore{pool: pool}
	if err := s.Migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	return s, nil
}

// Migrate executes the embedded schema SQL idempotently.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	sqlBytes, err := migrationFS.ReadFile("migrations/001_init.sql")
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, string(sqlBytes))
	return err
}

// NextLinkID allocates the next monotonic value from links_code_seq.
func (s *PostgresStore) NextLinkID(ctx context.Context) (int64, error) {
	var id int64
	if err := s.pool.QueryRow(ctx, `SELECT nextval('links_code_seq')`).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// CreateLink inserts a new shortened URL record.
func (s *PostgresStore) CreateLink(ctx context.Context, link *Link) error {
	var err error
	if link.ID > 0 {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO links (id, short_code, original_url, is_custom, expires_at)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id, created_at
		`, link.ID, link.ShortCode, link.OriginalURL, link.IsCustom, link.ExpiresAt).
			Scan(&link.ID, &link.CreatedAt)
	} else {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO links (short_code, original_url, is_custom, expires_at)
			VALUES ($1, $2, $3, $4)
			RETURNING id, created_at
		`, link.ShortCode, link.OriginalURL, link.IsCustom, link.ExpiresAt).
			Scan(&link.ID, &link.CreatedAt)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrAlreadyExists
		}
		return err
	}
	return nil
}

// GetLink fetches a single link by short_code.
func (s *PostgresStore) GetLink(ctx context.Context, code string) (*Link, error) {
	var l Link
	err := s.pool.QueryRow(ctx, `
		SELECT id, short_code, original_url, is_custom, click_count, created_at, expires_at
		FROM links
		WHERE short_code = $1
	`, code).Scan(
		&l.ID, &l.ShortCode, &l.OriginalURL, &l.IsCustom,
		&l.ClickCount, &l.CreatedAt, &l.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.Expired = l.ExpiresAt != nil && time.Now().After(*l.ExpiresAt)
	return &l, nil
}

// ListLinks returns paginated links optionally filtered by substring match.
func (s *PostgresStore) ListLinks(ctx context.Context, query string, limit, offset int) ([]Link, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}
	pattern := "%" + strings.TrimSpace(query) + "%"

	var total int64
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM links
		WHERE ($1 = '%%' OR short_code ILIKE $1 OR original_url ILIKE $1)
	`, pattern).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, short_code, original_url, is_custom, click_count, created_at, expires_at
		FROM links
		WHERE ($1 = '%%' OR short_code ILIKE $1 OR original_url ILIKE $1)
		ORDER BY created_at DESC
		LIMIT $2 OFFSET $3
	`, pattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	now := time.Now()
	links := make([]Link, 0, limit)
	for rows.Next() {
		var l Link
		if err := rows.Scan(
			&l.ID, &l.ShortCode, &l.OriginalURL, &l.IsCustom,
			&l.ClickCount, &l.CreatedAt, &l.ExpiresAt,
		); err != nil {
			return nil, 0, err
		}
		l.Expired = l.ExpiresAt != nil && now.After(*l.ExpiresAt)
		links = append(links, l)
	}
	return links, total, rows.Err()
}

// DeleteLink removes a link and cascades its click events.
func (s *PostgresStore) DeleteLink(ctx context.Context, code string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM links WHERE short_code = $1`, code)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// InsertClickBatch atomically writes click events and increments denormalized
// click counters inside a single transaction. If a referenced link was deleted
// concurrently before flush, unknown codes are safely skipped.
func (s *PostgresStore) InsertClickBatch(ctx context.Context, events []ClickEvent) error {
	if len(events) == 0 {
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	counts := make(map[string]int64, len(events))
	batch := &pgx.Batch{}
	for _, ev := range events {
		counts[ev.ShortCode]++
		batch.Queue(`
			INSERT INTO click_events (short_code, clicked_at, ip_hash, referrer, device_type, browser, os, cache_hit)
			SELECT $1::varchar, $2::timestamptz, $3::char(16), $4::varchar, $5::varchar, $6::varchar, $7::varchar, $8::boolean
			WHERE EXISTS (SELECT 1 FROM links WHERE short_code = $1::varchar)
		`, ev.ShortCode, ev.ClickedAt, ev.IPHash, ev.Referrer, ev.DeviceType, ev.Browser, ev.OS, ev.CacheHit)
	}

	br := tx.SendBatch(ctx, batch)
	for range events {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	if err := br.Close(); err != nil {
		return err
	}

	updBatch := &pgx.Batch{}
	for code, delta := range counts {
		updBatch.Queue(`UPDATE links SET click_count = click_count + $1 WHERE short_code = $2`, delta, code)
	}
	ubr := tx.SendBatch(ctx, updBatch)
	for range counts {
		if _, err := ubr.Exec(); err != nil {
			_ = ubr.Close()
			return err
		}
	}
	if err := ubr.Close(); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

type rangeSpec struct {
	name     string
	interval string
	step     string
	trunc    string
}

func resolveRange(rng string) rangeSpec {
	switch strings.ToLower(strings.TrimSpace(rng)) {
	case "1h":
		return rangeSpec{name: "1h", interval: "55 minutes", step: "5 minutes", trunc: "minute"}
	case "7d":
		return rangeSpec{name: "7d", interval: "6 days", step: "1 day", trunc: "day"}
	default:
		return rangeSpec{name: "24h", interval: "23 hours", step: "1 hour", trunc: "hour"}
	}
}

// GetLinkAnalytics returns time-series, unique visitors, cache hit ratio, and
// category breakdowns for a specific short code.
func (s *PostgresStore) GetLinkAnalytics(ctx context.Context, code string, rng string) (*AnalyticsSummary, error) {
	if _, err := s.GetLink(ctx, code); err != nil {
		return nil, err
	}
	spec := resolveRange(rng)
	out := &AnalyticsSummary{
		Scope:        code,
		Range:        spec.name,
		Series:       []TimeBucket{},
		Devices:      []BreakdownItem{},
		Browsers:     []BreakdownItem{},
		Referrers:    []BreakdownItem{},
		RecentClicks: []ClickEvent{},
	}

	// Totals within range
	var cacheHits int64
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT
			COUNT(*),
			COUNT(DISTINCT ip_hash),
			COALESCE(SUM(CASE WHEN cache_hit THEN 1 ELSE 0 END), 0)
		FROM click_events
		WHERE short_code = $1 AND clicked_at >= NOW() - INTERVAL '%s'
	`, spec.interval), code).Scan(&out.TotalClicks, &out.UniqueVisitors, &cacheHits)
	if err != nil {
		return nil, err
	}
	if out.TotalClicks > 0 {
		out.CacheHitPct = float64(cacheHits) / float64(out.TotalClicks) * 100
	}

	series, err := s.querySeries(ctx, spec, code)
	if err != nil {
		return nil, err
	}
	out.Series = series

	if out.Devices, err = s.queryBreakdown(ctx, "device_type", spec, code, 6); err != nil {
		return nil, err
	}
	if out.Browsers, err = s.queryBreakdown(ctx, "browser", spec, code, 6); err != nil {
		return nil, err
	}
	if out.Referrers, err = s.queryBreakdown(ctx, "referrer", spec, code, 6); err != nil {
		return nil, err
	}
	if out.RecentClicks, err = s.queryRecentClicks(ctx, code, 20); err != nil {
		return nil, err
	}
	return out, nil
}

// GetOverview returns global dashboard metrics, top links, time-series, and recent clicks.
func (s *PostgresStore) GetOverview(ctx context.Context, rng string) (*OverviewStats, error) {
	spec := resolveRange(rng)
	out := &OverviewStats{
		TopLinks:     []Link{},
		Series:       []TimeBucket{},
		Devices:      []BreakdownItem{},
		Browsers:     []BreakdownItem{},
		Referrers:    []BreakdownItem{},
		RecentClicks: []ClickEvent{},
	}

	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(click_count), 0) FROM links`).
		Scan(&out.TotalLinks, &out.TotalClicks); err != nil {
		return nil, err
	}
	if err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(DISTINCT ip_hash) FROM click_events
		WHERE clicked_at >= NOW() - INTERVAL '%s'
	`, spec.interval)).Scan(&out.UniqueVisitors); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, short_code, original_url, is_custom, click_count, created_at, expires_at
		FROM links
		ORDER BY click_count DESC, created_at DESC
		LIMIT 8
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.ID, &l.ShortCode, &l.OriginalURL, &l.IsCustom, &l.ClickCount, &l.CreatedAt, &l.ExpiresAt); err != nil {
			return nil, err
		}
		l.Expired = l.ExpiresAt != nil && now.After(*l.ExpiresAt)
		out.TopLinks = append(out.TopLinks, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if out.Series, err = s.querySeries(ctx, spec, ""); err != nil {
		return nil, err
	}
	if out.Devices, err = s.queryBreakdown(ctx, "device_type", spec, "", 6); err != nil {
		return nil, err
	}
	if out.Browsers, err = s.queryBreakdown(ctx, "browser", spec, "", 6); err != nil {
		return nil, err
	}
	if out.Referrers, err = s.queryBreakdown(ctx, "referrer", spec, "", 6); err != nil {
		return nil, err
	}
	if out.RecentClicks, err = s.queryRecentClicks(ctx, "", 25); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) querySeries(ctx context.Context, spec rangeSpec, code string) ([]TimeBucket, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if spec.name == "1h" {
		// 5-minute buckets over the last hour
		q := `
			WITH buckets AS (
				SELECT generate_series(
					to_timestamp(floor(extract(epoch FROM (NOW() - INTERVAL '55 minutes')) / 300) * 300),
					to_timestamp(floor(extract(epoch FROM NOW()) / 300) * 300),
					INTERVAL '5 minutes'
				) AS bucket
			)
			SELECT b.bucket, COUNT(c.id) AS clicks
			FROM buckets b
			LEFT JOIN click_events c
				ON to_timestamp(floor(extract(epoch FROM c.clicked_at) / 300) * 300) = b.bucket
				AND ($1 = '' OR c.short_code = $1)
			GROUP BY b.bucket
			ORDER BY b.bucket ASC
		`
		rows, err = s.pool.Query(ctx, q, code)
	} else {
		q := fmt.Sprintf(`
			WITH buckets AS (
				SELECT generate_series(
					date_trunc('%s', NOW() - INTERVAL '%s'),
					date_trunc('%s', NOW()),
					INTERVAL '%s'
				) AS bucket
			)
			SELECT b.bucket, COUNT(c.id) AS clicks
			FROM buckets b
			LEFT JOIN click_events c
				ON date_trunc('%s', c.clicked_at) = b.bucket
				AND ($1 = '' OR c.short_code = $1)
			GROUP BY b.bucket
			ORDER BY b.bucket ASC
		`, spec.trunc, spec.interval, spec.trunc, spec.step, spec.trunc)
		rows, err = s.pool.Query(ctx, q, code)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TimeBucket, 0, 24)
	for rows.Next() {
		var tb TimeBucket
		if err := rows.Scan(&tb.Bucket, &tb.Clicks); err != nil {
			return nil, err
		}
		out = append(out, tb)
	}
	return out, rows.Err()
}

func (s *PostgresStore) queryBreakdown(ctx context.Context, column string, spec rangeSpec, code string, limit int) ([]BreakdownItem, error) {
	// Strict allowlist prevents SQL injection.
	switch column {
	case "device_type", "browser", "referrer", "os":
	default:
		return nil, fmt.Errorf("invalid breakdown column %q", column)
	}
	q := fmt.Sprintf(`
		SELECT %s AS label, COUNT(*) AS cnt
		FROM click_events
		WHERE ($1 = '' OR short_code = $1)
		  AND clicked_at >= NOW() - INTERVAL '%s'
		GROUP BY %s
		ORDER BY cnt DESC, label ASC
		LIMIT $2
	`, column, spec.interval, column)
	rows, err := s.pool.Query(ctx, q, code, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]BreakdownItem, 0, limit)
	for rows.Next() {
		var item BreakdownItem
		if err := rows.Scan(&item.Label, &item.Count); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *PostgresStore) queryRecentClicks(ctx context.Context, code string, limit int) ([]ClickEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT short_code, clicked_at, ip_hash, referrer, device_type, browser, os, cache_hit
		FROM click_events
		WHERE ($1 = '' OR short_code = $1)
		ORDER BY clicked_at DESC
		LIMIT $2
	`, code, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ClickEvent, 0, limit)
	for rows.Next() {
		var ev ClickEvent
		if err := rows.Scan(&ev.ShortCode, &ev.ClickedAt, &ev.IPHash, &ev.Referrer, &ev.DeviceType, &ev.Browser, &ev.OS, &ev.CacheHit); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Ping verifies live connectivity to PostgreSQL.
func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Close releases all pooled connections.
func (s *PostgresStore) Close() {
	s.pool.Close()
}
