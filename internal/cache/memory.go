package cache

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/store"
)

// LinkResolver abstracts cache-aside link resolution (Redis in multi-instance
// Docker/BYOP deployments, in-memory TTL cache in single-instance Starter Tier).
type LinkResolver interface {
	Resolve(ctx context.Context, code string, loader func(context.Context, string) (*store.Link, error)) (*LookupResult, error)
	Set(ctx context.Context, link *store.Link) error
	Delete(ctx context.Context, code string) error
}

type memEntry struct {
	originalURL string
	expiresAt   *time.Time
	notFound    bool
	cacheExpire time.Time
}

// MemoryCache implements LinkResolver in-process with negative caching,
// ±10% TTL jitter, and singleflight stampede protection.
type MemoryCache struct {
	mu          sync.RWMutex
	items       map[string]memEntry
	ttl         time.Duration
	negativeTTL time.Duration
	metrics     *metrics.Registry
	sf          singleflight.Group
}

// NewMemoryCache returns an initialized in-memory cache-aside store.
func NewMemoryCache(ttl, negativeTTL time.Duration, m *metrics.Registry) *MemoryCache {
	return &MemoryCache{
		items:       make(map[string]memEntry),
		ttl:         ttl,
		negativeTTL: negativeTTL,
		metrics:     m,
	}
}

// Resolve checks memory first and coalesces concurrent cold misses via singleflight.
func (c *MemoryCache) Resolve(ctx context.Context, code string, loader func(context.Context, string) (*store.Link, error)) (*LookupResult, error) {
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.items[code]
	c.mu.RUnlock()

	if ok && now.Before(entry.cacheExpire) {
		if entry.notFound {
			c.metrics.CacheNegativeHits.Add(1)
			return nil, store.ErrNotFound
		}
		if entry.expiresAt != nil && now.After(*entry.expiresAt) {
			_ = c.Delete(ctx, code)
			return nil, store.ErrExpired
		}
		c.metrics.CacheHitsTotal.Add(1)
		return &LookupResult{
			OriginalURL: entry.originalURL,
			CacheHit:    true,
		}, nil
	}

	c.metrics.CacheMissesTotal.Add(1)

	v, loadErr, _ := c.sf.Do(code, func() (any, error) {
		link, dbErr := loader(ctx, code)
		if dbErr != nil {
			if errors.Is(dbErr, store.ErrNotFound) {
				c.mu.Lock()
				c.items[code] = memEntry{
					notFound:    true,
					cacheExpire: time.Now().Add(jitterTTL(c.negativeTTL)),
				}
				c.mu.Unlock()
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

// Set caches a link with TTL jitter capped by the link's expiration.
func (c *MemoryCache) Set(_ context.Context, link *store.Link) error {
	ttl := jitterTTL(c.ttl)
	if link.ExpiresAt != nil {
		remaining := time.Until(*link.ExpiresAt)
		if remaining <= 0 {
			return c.Delete(context.Background(), link.ShortCode)
		}
		if remaining < ttl {
			ttl = remaining
		}
	}
	c.mu.Lock()
	c.items[link.ShortCode] = memEntry{
		originalURL: link.OriginalURL,
		expiresAt:   link.ExpiresAt,
		cacheExpire: time.Now().Add(ttl),
	}
	// Light cap eviction to keep memory bounded on free-tier containers.
	if len(c.items) > 10_000 {
		now := time.Now()
		for k, v := range c.items {
			if now.After(v.cacheExpire) {
				delete(c.items, k)
			}
		}
	}
	c.mu.Unlock()
	return nil
}

// Delete removes a cached entry.
func (c *MemoryCache) Delete(_ context.Context, code string) error {
	c.mu.Lock()
	delete(c.items, code)
	c.mu.Unlock()
	return nil
}
