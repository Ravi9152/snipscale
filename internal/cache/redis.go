package cache

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/store"
)

const (
	keyPrefix        = "snip:link:"
	notFoundSentinel = "__SNIP_NOT_FOUND__"
)

// CachedLink stores the minimal payload required on the hot redirect path.
type CachedLink struct {
	ShortCode   string     `json:"c"`
	OriginalURL string     `json:"u"`
	ExpiresAt   *time.Time `json:"e,omitempty"`
}

// LinkCache implements the cache-aside pattern over Redis with:
//   - Negative caching (defeats cache penetration from nonexistent codes)
//   - TTL jitter ±10% (prevents cache avalanche / simultaneous mass expiry)
//   - Singleflight deduplication (prevents cache stampede on hot cold-starts)
type LinkCache struct {
	client      *redis.Client
	ttl         time.Duration
	negativeTTL time.Duration
	metrics     *metrics.Registry
	sf          singleflight.Group
}

// NewLinkCache wraps a Redis client with cache-aside helpers.
func NewLinkCache(client *redis.Client, ttl, negativeTTL time.Duration, m *metrics.Registry) *LinkCache {
	return &LinkCache{
		client:      client,
		ttl:         ttl,
		negativeTTL: negativeTTL,
		metrics:     m,
	}
}

// LookupResult describes a resolved short code along with whether it was served from cache.
type LookupResult struct {
	OriginalURL string
	CacheHit    bool
}

// Resolve retrieves a short code using Redis first, coalescing concurrent misses
// with singleflight so only one goroutine hits PostgreSQL for a given cold key.
func (c *LinkCache) Resolve(ctx context.Context, code string, loader func(context.Context, string) (*store.Link, error)) (*LookupResult, error) {
	key := keyPrefix + code

	// 1. Fast path: check Redis.
	val, err := c.client.Get(ctx, key).Result()
	if err == nil {
		if val == notFoundSentinel {
			c.metrics.CacheNegativeHits.Add(1)
			return nil, store.ErrNotFound
		}
		var item CachedLink
		if uErr := json.Unmarshal([]byte(val), &item); uErr == nil {
			if item.ExpiresAt != nil && time.Now().After(*item.ExpiresAt) {
				_ = c.Delete(ctx, code)
				return nil, store.ErrExpired
			}
			c.metrics.CacheHitsTotal.Add(1)
			return &LookupResult{
				OriginalURL: item.OriginalURL,
				CacheHit:    true,
			}, nil
		}
	} else if !errors.Is(err, redis.Nil) {
		// Graceful degradation: Redis hiccup falls back to DB.
		c.metrics.CacheErrorsTotal.Add(1)
	}

	c.metrics.CacheMissesTotal.Add(1)

	// 2. Slow path (stampede-protected via singleflight).
	v, loadErr, _ := c.sf.Do(code, func() (any, error) {
		link, dbErr := loader(ctx, code)
		if dbErr != nil {
			if errors.Is(dbErr, store.ErrNotFound) {
				// Negative cache sentinel shields PostgreSQL from random-code scans.
				_ = c.client.Set(ctx, key, notFoundSentinel, jitterTTL(c.negativeTTL)).Err()
			}
			return nil, dbErr
		}
		if link.ExpiresAt != nil && time.Now().After(*link.ExpiresAt) {
			return nil, store.ErrExpired
		}
		_ = c.Set(ctx, link)
		return link.OriginalURL, nil
	})
	if loadErr != nil {
		return nil, loadErr
	}
	return &LookupResult{
		OriginalURL: v.(string),
		CacheHit:    false,
	}, nil
}

// Set warms Redis for a newly created or fetched link with TTL capped by expiry.
func (c *LinkCache) Set(ctx context.Context, link *store.Link) error {
	payload, err := json.Marshal(CachedLink{
		ShortCode:   link.ShortCode,
		OriginalURL: link.OriginalURL,
		ExpiresAt:   link.ExpiresAt,
	})
	if err != nil {
		return err
	}

	ttl := jitterTTL(c.ttl)
	if link.ExpiresAt != nil {
		remaining := time.Until(*link.ExpiresAt)
		if remaining <= 0 {
			return c.Delete(ctx, link.ShortCode)
		}
		if remaining < ttl {
			ttl = remaining
		}
	}
	return c.client.Set(ctx, keyPrefix+link.ShortCode, payload, ttl).Err()
}

// Delete invalidates a cached link (called on DELETE /api/v1/links/{code}).
func (c *LinkCache) Delete(ctx context.Context, code string) error {
	return c.client.Del(ctx, keyPrefix+code).Err()
}

// jitterTTL applies ±10% randomness to prevent simultaneous mass cache expiration.
func jitterTTL(base time.Duration) time.Duration {
	if base <= 0 {
		return time.Minute
	}
	// Factor in [0.90, 1.10)
	factor := 0.90 + rand.Float64()*0.20
	return time.Duration(float64(base) * factor)
}
