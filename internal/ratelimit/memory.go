package ratelimit

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// RateLimiter abstracts sliding-window throttling (Redis Lua in multi-instance
// Docker/BYOP mode, mutex-protected sliding-window log on single-instance Starter Tier).
type RateLimiter interface {
	Allow(ctx context.Context, policy Policy, identifier string) (Decision, error)
	Peek(ctx context.Context, policy Policy, identifier string) (Decision, error)
	Reset(ctx context.Context, policy Policy, identifier string) error
}

// MemoryLimiter provides an exact, thread-safe in-process sliding-window log limiter.
type MemoryLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

// NewMemoryLimiter returns an initialized in-memory sliding-window rate limiter.
func NewMemoryLimiter() *MemoryLimiter {
	return &MemoryLimiter{
		buckets: make(map[string][]time.Time),
	}
}

// Allow checks and records a request atomically inside the rolling window.
func (m *MemoryLimiter) Allow(_ context.Context, policy Policy, identifier string) (Decision, error) {
	now := time.Now()
	cutoff := now.Add(-policy.Window)
	key := fmt.Sprintf("%s:%s", policy.Name, identifier)

	m.mu.Lock()
	defer m.mu.Unlock()

	ts := pruneTimestamps(m.buckets[key], cutoff)
	if len(ts) >= policy.Limit {
		m.buckets[key] = ts
		resetAt := ts[0].Add(policy.Window)
		retryAfter := resetAt.Sub(now)
		if retryAfter < time.Millisecond {
			retryAfter = time.Millisecond
		}
		return Decision{
			Allowed:    false,
			Limit:      policy.Limit,
			Remaining:  0,
			Current:    len(ts),
			ResetAt:    resetAt,
			RetryAfter: retryAfter,
			Window:     policy.Window,
			Policy:     policy.Name,
		}, nil
	}

	ts = append(ts, now)
	m.buckets[key] = ts
	resetAt := ts[0].Add(policy.Window)
	return Decision{
		Allowed:   true,
		Limit:     policy.Limit,
		Remaining: policy.Limit - len(ts),
		Current:   len(ts),
		ResetAt:   resetAt,
		Window:    policy.Window,
		Policy:    policy.Name,
	}, nil
}

// Peek returns current sliding-window occupancy without consuming quota.
func (m *MemoryLimiter) Peek(_ context.Context, policy Policy, identifier string) (Decision, error) {
	now := time.Now()
	cutoff := now.Add(-policy.Window)
	key := fmt.Sprintf("%s:%s", policy.Name, identifier)

	m.mu.Lock()
	defer m.mu.Unlock()

	ts := pruneTimestamps(m.buckets[key], cutoff)
	m.buckets[key] = ts
	resetAt := now.Add(policy.Window)
	if len(ts) > 0 {
		resetAt = ts[0].Add(policy.Window)
	}
	rem := policy.Limit - len(ts)
	if rem < 0 {
		rem = 0
	}
	return Decision{
		Allowed:   len(ts) < policy.Limit,
		Limit:     policy.Limit,
		Remaining: rem,
		Current:   len(ts),
		ResetAt:   resetAt,
		Window:    policy.Window,
		Policy:    policy.Name,
	}, nil
}

// Reset clears the sliding window for (policy, identifier).
func (m *MemoryLimiter) Reset(_ context.Context, policy Policy, identifier string) error {
	key := fmt.Sprintf("%s:%s", policy.Name, identifier)
	m.mu.Lock()
	delete(m.buckets, key)
	m.mu.Unlock()
	return nil
}

func pruneTimestamps(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	return append([]time.Time(nil), ts[idx:]...)
}
