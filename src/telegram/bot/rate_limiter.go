package bot

// =============================================================================
// ESSENTIAL PROCESS:
// Enforces sliding-window rate limiting and anti-flooding controls per Telegram models.ConversationKey
// to protect microservices and prevent Telegram API 429 Too Many Requests penalties.
//
// DATA FLOW:
// 1. RateLimitMiddleware intercepts incoming updates before logging or handler execution.
// 2. Allow checks recent timestamps for the client; if within limit, records timestamp and allows.
// 3. If limit is exceeded, throttles the request and alerts the user at most once per cooldown window.
// 4. Subsequent flooded requests within cooldown are silently dropped to avoid outbound spam.
//
// KEY PARAMETERS:
// - maxRequests: Maximum permitted requests within the sliding window (default 60).
// - window: Sliding window duration (default 2s).
// - cooldown: Minimum interval between user throttle warnings (default 3s).
// =============================================================================

import (
	"sync"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/models"
)

// -----------------------------------------------------------------------------

const (
	// DefaultBurstLimit allows up to 60 requests per window for high-speed UI interaction.
	DefaultBurstLimit = 60
	// DefaultRateWindow is the sliding window duration.
	DefaultRateWindow = 2 * time.Second
	// DefaultRateCooldown is the minimum interval between throttle warnings sent to the user.
	DefaultRateCooldown = 3 * time.Second
	// MaxTrackedClients caps the in-memory rate limiter client map to prevent unbounded growth.
	MaxTrackedClients = 4096
	// maxTrackedUnauthClients caps the isolated unauthorized-sender cooldown map.
	maxTrackedUnauthClients = 256
)

type clientBucket struct {
	timestamps  []time.Time
	lastWarning time.Time
	lastSeen    time.Time
}

// -----------------------------------------------------------------------------

// RateLimiter tracks recent activity per models.ConversationKey and enforces flood protection.
type RateLimiter struct {
	mu              sync.Mutex
	maxRequests     int
	window          time.Duration
	cooldown        time.Duration
	clients         map[models.ConversationKey]*clientBucket
	unauthCooldowns map[models.ConversationKey]time.Time
	lastCleanup     time.Time
}

// -----------------------------------------------------------------------------

// NewRateLimiter instantiates a sliding-window rate limiter with sensible defaults.
func NewRateLimiter(maxRequests int, window, cooldown time.Duration) *RateLimiter {
	if maxRequests <= 0 {
		maxRequests = DefaultBurstLimit
	}
	if window <= 0 {
		window = DefaultRateWindow
	}
	if cooldown <= 0 {
		cooldown = DefaultRateCooldown
	}
	return &RateLimiter{
		maxRequests:     maxRequests,
		window:          window,
		cooldown:        cooldown,
		clients:         make(map[models.ConversationKey]*clientBucket),
		unauthCooldowns: make(map[models.ConversationKey]time.Time),
		lastCleanup:     time.Now(),
	}
}

// -----------------------------------------------------------------------------

// SetMaxRequests updates the sliding-window burst ceiling in-place without resetting client history.
func (rl *RateLimiter) SetMaxRequests(limit int) {
	if rl == nil || limit <= 0 {
		return
	}
	rl.mu.Lock()
	rl.maxRequests = limit
	rl.mu.Unlock()
}

// -----------------------------------------------------------------------------

// AllowUnauthorizedNotice enforces per-ConversationKey cooldown throttling for unauthorized
// rejection notices without allocating sliding-window buckets in the authorized client map.
func (rl *RateLimiter) AllowUnauthorizedNotice(key models.ConversationKey) bool {
	if rl == nil {
		return true
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	if last, ok := rl.unauthCooldowns[key]; ok {
		if now.Sub(last) < rl.cooldown {
			return false
		}
		rl.unauthCooldowns[key] = now
		return true
	}

	if len(rl.unauthCooldowns) >= maxTrackedUnauthClients {
		for k, ts := range rl.unauthCooldowns {
			if now.Sub(ts) >= rl.cooldown {
				delete(rl.unauthCooldowns, k)
			}
		}
		if len(rl.unauthCooldowns) >= maxTrackedUnauthClients {
			clear(rl.unauthCooldowns)
		}
	}

	rl.unauthCooldowns[key] = now
	return true
}

// -----------------------------------------------------------------------------

// Allow determines if an update from the given models.ConversationKey is permitted.
// Returns (allowed=true, sendWarning=false) if permitted.
// If throttled, returns (allowed=false, sendWarning=true) on first excess,
// and (allowed=false, sendWarning=false) for subsequent floods within cooldown.
func (rl *RateLimiter) Allow(key models.ConversationKey) (bool, bool) {
	if rl == nil {
		return true, false
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()

	// Lazy cleanup every 60 seconds
	if now.Sub(rl.lastCleanup) > time.Minute {
		cutoff := now.Add(-2 * rl.window)
		for k, b := range rl.clients {
			if len(b.timestamps) == 0 && b.lastWarning.Before(cutoff) {
				delete(rl.clients, k)
			} else if len(b.timestamps) > 0 && b.timestamps[len(b.timestamps)-1].Before(cutoff) && b.lastWarning.Before(cutoff) {
				delete(rl.clients, k)
			}
		}
		rl.lastCleanup = now
	}

	bucket, exists := rl.clients[key]
	if !exists {
		if len(rl.clients) >= MaxTrackedClients {
			var oldestKey models.ConversationKey
			var oldestTime time.Time
			first := true
			for k, b := range rl.clients {
				if now.Sub(b.lastSeen) > 2*rl.window && now.Sub(b.lastWarning) > 2*rl.window {
					delete(rl.clients, k)
					continue
				}
				if first || b.lastSeen.Before(oldestTime) {
					oldestKey = k
					oldestTime = b.lastSeen
					first = false
				}
			}
			if len(rl.clients) >= MaxTrackedClients && !first {
				delete(rl.clients, oldestKey)
			}
		}
		bucket = &clientBucket{
			timestamps: make([]time.Time, 0, rl.maxRequests),
		}
		rl.clients[key] = bucket
	}
	bucket.lastSeen = now

	// Evict timestamps outside the sliding window
	threshold := now.Add(-rl.window)
	validIdx := 0
	for i, ts := range bucket.timestamps {
		if ts.After(threshold) {
			validIdx = i
			break
		}
		validIdx = i + 1
	}
	if validIdx > 0 {
		bucket.timestamps = bucket.timestamps[validIdx:]
	}

	if len(bucket.timestamps) < rl.maxRequests {
		bucket.timestamps = append(bucket.timestamps, now)
		return true, false
	}

	// Limit exceeded: decide whether to send throttle warning
	if now.Sub(bucket.lastWarning) >= rl.cooldown {
		bucket.lastWarning = now
		return false, true
	}

	return false, false
}
