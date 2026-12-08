package mcp

import (
	"sync"
	"time"
)

const (
	defaultRecallBurstCapacity = 6
	defaultRecallBurstRefill   = 10 * time.Second
	maxBurstBuckets            = 1024
)

type burstKey struct {
	agentID  string
	scopeKey string
}

type tokenBucket struct {
	tokens     float64
	lastRefill time.Time
}

type burstGuard struct {
	mu       sync.Mutex
	capacity int
	refill   time.Duration
	now      func() time.Time
	buckets  map[burstKey]*tokenBucket
}

func newBurstGuard(capacity int, refill time.Duration, now func() time.Time) *burstGuard {
	if capacity == 0 {
		capacity = defaultRecallBurstCapacity
	}
	if refill <= 0 {
		refill = defaultRecallBurstRefill
	}
	if now == nil {
		now = time.Now
	}
	return &burstGuard{
		capacity: capacity,
		refill:   refill,
		now:      now,
		buckets:  make(map[burstKey]*tokenBucket),
	}
}

func (g *burstGuard) allow(agentID, scopeKey string) bool {
	if g == nil || g.capacity < 0 {
		return true
	}
	key := burstKey{agentID: agentID, scopeKey: scopeKey}
	now := g.now()

	g.mu.Lock()
	defer g.mu.Unlock()

	b, ok := g.buckets[key]
	if !ok {
		if len(g.buckets) >= maxBurstBuckets {
			staleCutoff := now.Add(-time.Duration(g.capacity) * g.refill * 2)
			for k, bucket := range g.buckets {
				if bucket.lastRefill.Before(staleCutoff) {
					delete(g.buckets, k)
				}
			}
			for len(g.buckets) >= maxBurstBuckets {
				var oldestKey burstKey
				var oldestTime time.Time
				first := true
				for k, bucket := range g.buckets {
					if first || bucket.lastRefill.Before(oldestTime) {
						oldestKey = k
						oldestTime = bucket.lastRefill
						first = false
					}
				}
				delete(g.buckets, oldestKey)
			}
		}
		g.buckets[key] = &tokenBucket{
			tokens:     float64(g.capacity - 1),
			lastRefill: now,
		}
		return true
	}

	if elapsed := now.Sub(b.lastRefill); elapsed > 0 {
		b.tokens += float64(elapsed) / float64(g.refill)
		if b.tokens > float64(g.capacity) {
			b.tokens = float64(g.capacity)
		}
		b.lastRefill = now
	}

	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

func (g *burstGuard) budget() int {
	if g == nil || g.capacity <= 0 {
		return defaultRecallBurstCapacity
	}
	return g.capacity
}
