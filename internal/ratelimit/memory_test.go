package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryLimiterExactThrottleRecoveryAndReset(t *testing.T) {
	lim := NewMemoryLimiter()
	pol := Policy{Name: "mem_exact", Limit: 5, Window: 200 * time.Millisecond}
	ctx := context.Background()

	for i := 1; i <= 5; i++ {
		dec, err := lim.Allow(ctx, pol, "client-a")
		if err != nil || !dec.Allowed {
			t.Fatalf("req #%d unexpectedly blocked: %+v err=%v", i, dec, err)
		}
		if dec.Remaining != 5-i {
			t.Fatalf("req #%d remaining=%d, want %d", i, dec.Remaining, 5-i)
		}
	}

	// Peek must not consume quota
	peek, _ := lim.Peek(ctx, pol, "client-a")
	if peek.Current != 5 || peek.Remaining != 0 || peek.Allowed {
		t.Fatalf("unexpected peek state: %+v", peek)
	}

	// 6th request blocked with Retry-After >= 1s
	blocked, _ := lim.Allow(ctx, pol, "client-a")
	if blocked.Allowed || blocked.RetryAfterSeconds() < 1 {
		t.Fatalf("expected HTTP 429 decision with Retry-After>=1, got %+v", blocked)
	}

	// Reset clears quota immediately
	_ = lim.Reset(ctx, pol, "client-a")
	afterReset, _ := lim.Allow(ctx, pol, "client-a")
	if !afterReset.Allowed || afterReset.Remaining != 4 {
		t.Fatalf("expected clean state after Reset, got %+v", afterReset)
	}

	// Wait past sliding window to confirm natural recovery
	time.Sleep(240 * time.Millisecond)
	recovered, _ := lim.Peek(ctx, pol, "client-a")
	if recovered.Current != 0 || recovered.Remaining != 5 {
		t.Fatalf("expected window recovery to 0/5, got %+v", recovered)
	}
}

func TestMemoryLimiterAtomicConcurrency(t *testing.T) {
	lim := NewMemoryLimiter()
	pol := Policy{Name: "mem_concurrent", Limit: 10, Window: 2 * time.Second}
	ctx := context.Background()

	var allowed, blocked atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dec, _ := lim.Allow(ctx, pol, "burst-user")
			if dec.Allowed {
				allowed.Add(1)
			} else {
				blocked.Add(1)
			}
		}()
	}
	wg.Wait()

	if allowed.Load() != 10 || blocked.Load() != 30 {
		t.Fatalf("expected 10 allowed / 30 blocked, got %d allowed / %d blocked", allowed.Load(), blocked.Load())
	}
}
