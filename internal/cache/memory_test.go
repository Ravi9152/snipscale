package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/store"
)

func TestMemoryCacheHitMissAndNegativeCaching(t *testing.T) {
	reg := metrics.NewRegistry()
	c := NewMemoryCache(time.Minute, 5*time.Second, reg)
	ctx := context.Background()

	var dbCalls atomic.Int64
	loader := func(_ context.Context, code string) (*store.Link, error) {
		dbCalls.Add(1)
		if code == "exists" {
			return &store.Link{ShortCode: "exists", OriginalURL: "https://go.dev"}, nil
		}
		return nil, store.ErrNotFound
	}

	// 1. Cold miss loads from DB and warms cache
	res, err := c.Resolve(ctx, "exists", loader)
	if err != nil || res.CacheHit || res.OriginalURL != "https://go.dev" {
		t.Fatalf("expected cold miss with https://go.dev, got res=%+v err=%v", res, err)
	}

	// 2. Subsequent lookup is served from cache (no DB call)
	res, err = c.Resolve(ctx, "exists", loader)
	if err != nil || !res.CacheHit {
		t.Fatalf("expected cache HIT, got res=%+v err=%v", res, err)
	}
	if dbCalls.Load() != 1 {
		t.Fatalf("expected 1 DB call, got %d", dbCalls.Load())
	}

	// 3. Negative caching shields DB from repeated nonexistent-code lookups
	if _, err := c.Resolve(ctx, "missing", loader); err != store.ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := c.Resolve(ctx, "missing", loader); err != store.ErrNotFound {
		t.Fatalf("expected cached ErrNotFound, got %v", err)
	}
	if dbCalls.Load() != 2 {
		t.Fatalf("negative cache failed to shield DB: expected 2 DB calls, got %d", dbCalls.Load())
	}
	if reg.CacheNegativeHits.Load() != 1 {
		t.Fatalf("expected 1 negative hit metric, got %d", reg.CacheNegativeHits.Load())
	}

	// 4. Delete invalidates cached key
	_ = c.Delete(ctx, "exists")
	res, err = c.Resolve(ctx, "exists", loader)
	if err != nil || res.CacheHit {
		t.Fatalf("expected miss after Delete, got res=%+v err=%v", res, err)
	}
}

func TestMemoryCacheSingleflightCoalescesStampede(t *testing.T) {
	reg := metrics.NewRegistry()
	c := NewMemoryCache(time.Minute, 5*time.Second, reg)
	ctx := context.Background()

	var dbCalls atomic.Int64
	loader := func(_ context.Context, code string) (*store.Link, error) {
		dbCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		return &store.Link{ShortCode: code, OriginalURL: "https://redis.io"}, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := c.Resolve(ctx, "viral", loader)
			if err != nil || res.OriginalURL != "https://redis.io" {
				t.Errorf("unexpected resolve result: res=%+v err=%v", res, err)
			}
		}()
	}
	wg.Wait()

	if dbCalls.Load() != 1 {
		t.Fatalf("singleflight failed: expected exactly 1 DB call across 20 concurrent misses, got %d", dbCalls.Load())
	}
}

func TestJitterTTLWithinBounds(t *testing.T) {
	base := 100 * time.Second
	for i := 0; i < 200; i++ {
		d := jitterTTL(base)
		if d < 90*time.Second || d >= 110*time.Second {
			t.Fatalf("jitterTTL(%v) = %v outside ±10%% bounds", base, d)
		}
	}
}
