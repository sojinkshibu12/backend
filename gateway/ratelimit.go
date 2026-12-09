package main

import (
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const bucketIdleTTL = 10 * time.Minute
const maxBuckets = 10000

type bucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

type requestLimits struct {
	mu      sync.Mutex
	buckets map[string]bucket
	sweepAt time.Time
}

// allow returns the number of seconds until a rejected client should retry.
func (l *requestLimits) allow(key string, requestsPerSecond float64, burst int, now time.Time) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.sweepAt) {
		for k, b := range l.buckets {
			if now.Sub(b.lastSeen) >= bucketIdleTTL {
				delete(l.buckets, k)
			}
		}
		l.sweepAt = now.Add(time.Minute)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxBuckets {
			return 60
		}
		b.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), burst)
	}
	b.lastSeen = now
	l.buckets[key] = b
	if b.limiter.AllowN(now, 1) {
		return 0
	}
	return int64(min(3600, math.Ceil(1/requestsPerSecond)))
}
