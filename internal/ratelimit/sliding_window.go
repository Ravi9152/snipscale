package ratelimit

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// slidingWindowScript implements an atomic Redis sliding-window log rate limiter.
// Uses Redis server TIME so multiple stateless API replicas share one consistent clock.
//
// KEYS[1]: rate limit sorted set key
// ARGV[1]: window size in milliseconds
// ARGV[2]: max allowed requests in window
// ARGV[3]: unique member suffix (prevents collisions for same-millisecond bursts)
//
// Returns: {allowed (1/0), remaining, reset_epoch_ms, retry_after_ms, current_count}
var slidingWindowScript = redis.NewScript(`
local key = KEYS[1]
local window_ms = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
local member_id = ARGV[3]

local t = redis.call('TIME')
local now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local window_start = now_ms - window_ms

-- 1. Evict timestamps outside the rolling window
redis.call('ZREMRANGEBYSCORE', key, '-inf', window_start)

-- 2. Count active requests in current window
local current = redis.call('ZCARD', key)

if current >= limit then
    local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
    local retry_after_ms = window_ms
    local reset_ms = now_ms + window_ms
    if oldest and #oldest >= 2 then
        local oldest_score = tonumber(oldest[2])
        reset_ms = oldest_score + window_ms
        retry_after_ms = math.max(1, reset_ms - now_ms)
    end
    redis.call('PEXPIRE', key, window_ms)
    return {0, 0, reset_ms, retry_after_ms, current}
end

-- 3. Record this request with a unique member and refresh TTL
redis.call('ZADD', key, now_ms, tostring(now_ms) .. ':' .. member_id)
redis.call('PEXPIRE', key, window_ms)

local remaining = limit - (current + 1)
local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
local reset_ms = now_ms + window_ms
if oldest and #oldest >= 2 then
    reset_ms = tonumber(oldest[2]) + window_ms
end

return {1, remaining, reset_ms, 0, current + 1}
`)

// peekScript inspects current sliding-window usage without consuming quota.
var peekScript = redis.NewScript(`
local key = KEYS[1]
local window_ms = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])

local t = redis.call('TIME')
local now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local window_start = now_ms - window_ms

redis.call('ZREMRANGEBYSCORE', key, '-inf', window_start)
local current = redis.call('ZCARD', key)
local remaining = math.max(0, limit - current)

local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
local reset_ms = now_ms + window_ms
if oldest and #oldest >= 2 then
    reset_ms = tonumber(oldest[2]) + window_ms
end

return {current, remaining, reset_ms}
`)

// Policy defines the request quota for a logical route bucket.
type Policy struct {
	Name   string
	Limit  int
	Window time.Duration
}

// Decision captures the outcome of a rate limit check.
type Decision struct {
	Allowed      bool          `json:"allowed"`
	Limit        int           `json:"limit"`
	Remaining    int           `json:"remaining"`
	Current      int           `json:"current"`
	ResetAt      time.Time     `json:"reset_at"`
	RetryAfter   time.Duration `json:"retry_after"`
	Window       time.Duration `json:"window"`
	Policy       string        `json:"policy"`
	DegradedOpen bool          `json:"degraded_open,omitempty"`
}

// RetryAfterSeconds returns an HTTP-compliant integer Retry-After value (>= 1 when blocked).
func (d Decision) RetryAfterSeconds() int {
	if d.Allowed {
		return 0
	}
	secs := int(math.Ceil(d.RetryAfter.Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

// Limiter coordinates atomic sliding-window checks against Redis.
type Limiter struct {
	client   *redis.Client
	failOpen bool
	seq      atomic.Uint64
}

// NewLimiter returns a Redis-backed sliding-window rate limiter.
func NewLimiter(client *redis.Client, failOpen bool) *Limiter {
	return &Limiter{
		client:   client,
		failOpen: failOpen,
	}
}

// Allow checks and consumes one slot for (policy, identifier).
func (l *Limiter) Allow(ctx context.Context, policy Policy, identifier string) (Decision, error) {
	key := fmt.Sprintf("snip:rl:%s:%s", policy.Name, identifier)
	windowMS := policy.Window.Milliseconds()
	seq := l.seq.Add(1)
	memberID := fmt.Sprintf("%d-%d", time.Now().UnixNano(), seq)

	res, err := slidingWindowScript.Run(ctx, l.client, []string{key}, windowMS, policy.Limit, memberID).Int64Slice()
	if err != nil {
		if l.failOpen {
			return Decision{
				Allowed:      true,
				Limit:        policy.Limit,
				Remaining:    policy.Limit,
				ResetAt:      time.Now().Add(policy.Window),
				Window:       policy.Window,
				Policy:       policy.Name,
				DegradedOpen: true,
			}, err
		}
		return Decision{
			Allowed:    false,
			Limit:      policy.Limit,
			Remaining:  0,
			ResetAt:    time.Now().Add(policy.Window),
			RetryAfter: time.Second,
			Window:     policy.Window,
			Policy:     policy.Name,
		}, err
	}

	return Decision{
		Allowed:    res[0] == 1,
		Limit:      policy.Limit,
		Remaining:  int(res[1]),
		ResetAt:    time.UnixMilli(res[2]),
		RetryAfter: time.Duration(res[3]) * time.Millisecond,
		Current:    int(res[4]),
		Window:     policy.Window,
		Policy:     policy.Name,
	}, nil
}

// Peek returns current sliding-window occupancy without incrementing the counter.
func (l *Limiter) Peek(ctx context.Context, policy Policy, identifier string) (Decision, error) {
	key := fmt.Sprintf("snip:rl:%s:%s", policy.Name, identifier)
	res, err := peekScript.Run(ctx, l.client, []string{key}, policy.Window.Milliseconds(), policy.Limit).Int64Slice()
	if err != nil {
		return Decision{}, err
	}
	return Decision{
		Allowed:   int(res[0]) < policy.Limit,
		Limit:     policy.Limit,
		Remaining: int(res[1]),
		Current:   int(res[0]),
		ResetAt:   time.UnixMilli(res[2]),
		Window:    policy.Window,
		Policy:    policy.Name,
	}, nil
}

// Reset clears a client's sliding window (useful for tests and admin demos).
func (l *Limiter) Reset(ctx context.Context, policy Policy, identifier string) error {
	key := fmt.Sprintf("snip:rl:%s:%s", policy.Name, identifier)
	return l.client.Del(ctx, key).Err()
}
