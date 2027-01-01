package ratelimit

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func testRedisClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		addr = os.Getenv("REDIS_ADDR")
	}
	if addr == "" {
		t.Skip("skipping Redis integration test (set TEST_REDIS_ADDR to enable)")
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping Redis integration test (unreachable at %s: %v)", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSlidingWindowExactThrottleAndRecovery(t *testing.T) {
	client := testRedisClient(t)
	limiter := NewLimiter(client, false)
	policy := Policy{
		Name:   "test_exact",
		Limit:  5,
		Window: 600 * time.Millisecond,
	}
	id := "unit-client-1"
	ctx := context.Background()
	_ = limiter.Reset(ctx, policy, id)
	t.Cleanup(func() { _ = limiter.Reset(ctx, policy, id) })

	for i := 1; i <= 5; i++ {
		dec, err := limiter.Allow(ctx, policy, id)
		if err != nil {
			t.Fatalf("Allow #%d error: %v", i, err)
		}
		if !dec.Allowed {
			t.Fatalf("Allow #%d unexpectedly blocked", i)
		}
		if dec.Remaining != 5-i {
			t.Fatalf("Allow #%d remaining=%d, want %d", i, dec.Remaining, 5-i)
		}
	}

	// 6th request must be throttled with HTTP 429 semantics.
	blocked, err := limiter.Allow(ctx, policy, id)
	if err != nil {
		t.Fatalf("Allow #6 error: %v", err)
	}
	if blocked.Allowed {
		t.Fatalf("expected request #6 to be throttled")
	}
	if blocked.RetryAfterSeconds() < 1 {
		t.Fatalf("expected Retry-After >= 1s, got %d", blocked.RetryAfterSeconds())
	}

	// After window slides past, requests must be permitted again.
	time.Sleep(700 * time.Millisecond)
	recovered, err := limiter.Allow(ctx, policy, id)
	if err != nil || !recovered.Allowed {
		t.Fatalf("expected request after window recovery to succeed, got allowed=%v err=%v", recovered.Allowed, err)
	}
}

func TestSlidingWindowAtomicConcurrency(t *testing.T) {
	client := testRedisClient(t)
	limiter := NewLimiter(client, false)
	policy := Policy{
		Name:   "test_concurrent",
		Limit:  10,
		Window: 3 * time.Second,
	}
	id := "burst-client"
	ctx := context.Background()
	_ = limiter.Reset(ctx, policy, id)
	t.Cleanup(func() { _ = limiter.Reset(ctx, policy, id) })

	var allowed, blocked atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dec, err := limiter.Allow(ctx, policy, id)
			if err != nil {
				t.Errorf("concurrent Allow error: %v", err)
				return
			}
			if dec.Allowed {
				allowed.Add(1)
			} else {
				blocked.Add(1)
			}
		}()
	}
	wg.Wait()

	if allowed.Load() != 10 {
		t.Fatalf("expected EXACTLY 10 allowed under 40 concurrent bursts, got %d (blocked=%d)", allowed.Load(), blocked.Load())
	}
	if blocked.Load() != 30 {
		t.Fatalf("expected EXACTLY 30 blocked, got %d", blocked.Load())
	}
}
