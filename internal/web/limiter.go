package web

import (
	"sync"
	"time"
)

// keyedLimiter is a fixed-window counter per key (an address or an email).
// It is process-local: with several replicas the effective limit is
// multiplied, and a restart forgets the counts.
type keyedLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	clock   func() time.Time
	buckets map[string]*bucket
}

type bucket struct {
	start time.Time
	count int
}

// maxBuckets bounds the limiter's memory. When it is reached, expired
// buckets are dropped; if every bucket is still live the limiter refuses new
// keys until some expire, which fails closed under a flood.
const maxBuckets = 50_000

func newKeyedLimiter(max int, window time.Duration, clock func() time.Time) *keyedLimiter {
	return &keyedLimiter{max: max, window: window, clock: clock, buckets: make(map[string]*bucket)}
}

// Allow counts one event for key and reports whether it is within the limit.
func (l *keyedLimiter) Allow(key string) bool {
	now := l.clock()
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[key]
	if b == nil || now.Sub(b.start) >= l.window {
		if b == nil && len(l.buckets) >= maxBuckets {
			l.prune(now)
			if len(l.buckets) >= maxBuckets {
				return false
			}
		}
		b = &bucket{start: now}
		l.buckets[key] = b
	}
	b.count++
	return b.count <= l.max
}

// Reset forgets a key, for example after a successful sign-in.
func (l *keyedLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

func (l *keyedLimiter) prune(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.start) >= l.window {
			delete(l.buckets, k)
		}
	}
}
