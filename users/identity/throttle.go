package identity

import (
	"net"
	"strings"
	"sync"
	"time"
)

const attemptWindow = 15 * time.Minute
const maxAttemptKeys = 8192

type failures struct {
	count     int
	allowAt   time.Time
	expiresAt time.Time
}

type throttle struct {
	mu      sync.Mutex
	entries map[string]failures
	sweepAt time.Time
}

func loginKeys(email, address string) (string, string) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	return "account:" + strings.ToLower(email), "ip:" + host
}

func (t *throttle) delay(now time.Time, keys ...string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !now.Before(t.sweepAt) {
		for key, entry := range t.entries {
			if !now.Before(entry.expiresAt) {
				delete(t.entries, key)
			}
		}
		t.sweepAt = now.Add(time.Minute)
	}
	var delay time.Duration
	for _, key := range keys {
		entry, exists := t.entries[key]
		if !exists && len(t.entries) >= maxAttemptKeys {
			delay = max(delay, time.Minute)
		}
		if now.Before(entry.expiresAt) {
			delay = max(delay, entry.allowAt.Sub(now))
		}
	}
	return delay
}

func (t *throttle) fail(now time.Time, keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range keys {
		entry, exists := t.entries[key]
		if !exists && len(t.entries) >= maxAttemptKeys {
			continue
		}
		if !now.Before(entry.expiresAt) {
			entry = failures{}
		}
		entry.count = min(entry.count+1, 16)
		entry.expiresAt = now.Add(attemptWindow)
		if entry.count >= 3 {
			delay := min(time.Second<<min(entry.count-3, 8), time.Minute)
			entry.allowAt = now.Add(delay)
		}
		t.entries[key] = entry
	}
}

func (t *throttle) clearAccount(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, key)
}
