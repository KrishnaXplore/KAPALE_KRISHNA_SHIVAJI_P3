package gateway

import (
	"math"
	"sync"
	"time"
)

// Limit is a token bucket rate: Rate tokens per second, at most Burst.
type Limit struct {
	Rate  float64
	Burst float64
}

// Default limits (docs/phases/phase-6.md §4).
var (
	ServiceLimit = Limit{Rate: 200, Burst: 400}
	UserLimit    = Limit{Rate: 20, Burst: 40}
)

// RateLimiter keeps one in-memory token bucket per principal. Allow is
// O(1) under a sharded lock, so an over-limit principal is refused at once
// and never slows another principal.
type RateLimiter struct {
	shards [64]limiterShard
}

type limiterShard struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func fnv(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// Allow takes one token for key under l at now; if none is left it returns
// false and how long until one is.
func (r *RateLimiter) Allow(key string, l Limit, now time.Time) (bool, time.Duration) {
	sh := &r.shards[fnv(key)%uint32(len(r.shards))]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.buckets == nil {
		sh.buckets = map[string]*bucket{}
	}
	b := sh.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.Burst, last: now}
		sh.buckets[key] = b
	}
	b.tokens = math.Min(l.Burst, b.tokens+now.Sub(b.last).Seconds()*l.Rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.Rate * float64(time.Second))
}
