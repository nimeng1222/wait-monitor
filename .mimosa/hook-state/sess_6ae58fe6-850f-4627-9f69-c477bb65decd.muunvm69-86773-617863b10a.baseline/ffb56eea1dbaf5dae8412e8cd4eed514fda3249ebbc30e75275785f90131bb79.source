// Package streamlimit provides in-process quotas for long-lived message
// streams. A Lease tracks one connection while Limiter aggregates the same
// usage by caller key and process-wide totals.
package streamlimit

import (
	"sync"
	"time"
)

type Limits struct {
	Window                        time.Duration
	StateTTL                      time.Duration
	MaxConnectionsGlobal          int
	MaxConnectionsPerKey          int
	MaxMessagesPerConnection      int64
	MaxMessagesPerKey             int64
	MaxMessagesGlobal             int64
	MaxResponseBytesPerConnection int64
	MaxResponseBytesPerKey        int64
	MaxResponseBytesGlobal        int64
	MaxCostPerConnection          int64
	MaxCostPerKey                 int64
	MaxCostGlobal                 int64
}

type usage struct {
	messageTokens      float64
	responseByteTokens float64
	costTokens         float64
	lastRefill         time.Time
	connections        int
	lastSeen           time.Time
}

type Limiter struct {
	mu     sync.Mutex
	limits Limits
	now    func() time.Time
	global usage
	keys   map[string]*usage
}

type Lease struct {
	limiter  *Limiter
	key      string
	usage    usage
	released bool
}

func New(limits Limits) *Limiter {
	if limits.Window <= 0 {
		limits.Window = time.Minute
	}
	if limits.StateTTL <= 0 {
		limits.StateTTL = 10 * time.Minute
	}
	return &Limiter{
		limits: limits,
		now:    time.Now,
		keys:   make(map[string]*usage),
	}
}

func refill(tokens float64, limit int64, elapsed, window time.Duration) float64 {
	if limit <= 0 {
		return 0
	}
	capacity := float64(limit)
	tokens += capacity * float64(elapsed) / float64(window)
	if tokens > capacity {
		return capacity
	}
	return tokens
}

func refillUsage(state *usage, now time.Time, window time.Duration, messageLimit, responseByteLimit, costLimit int64) {
	if state.lastRefill.IsZero() || now.Before(state.lastRefill) {
		state.messageTokens = float64(messageLimit)
		state.responseByteTokens = float64(responseByteLimit)
		state.costTokens = float64(costLimit)
		state.lastRefill = now
		return
	}
	elapsed := now.Sub(state.lastRefill)
	state.messageTokens = refill(state.messageTokens, messageLimit, elapsed, window)
	state.responseByteTokens = refill(state.responseByteTokens, responseByteLimit, elapsed, window)
	state.costTokens = refill(state.costTokens, costLimit, elapsed, window)
	state.lastRefill = now
}

func hasTokens(tokens float64, delta, limit int64) bool {
	if delta < 0 {
		return false
	}
	return limit <= 0 || (delta <= limit && tokens >= float64(delta))
}

func (limiter *Limiter) purge(now time.Time) {
	for key, state := range limiter.keys {
		if state.connections == 0 && (now.Before(state.lastSeen) || now.Sub(state.lastSeen) >= limiter.limits.StateTTL) {
			delete(limiter.keys, key)
		}
	}
}

func (limiter *Limiter) Acquire(key string) (*Lease, bool) {
	now := limiter.now()
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.purge(now)

	if limiter.limits.MaxConnectionsGlobal > 0 && limiter.global.connections >= limiter.limits.MaxConnectionsGlobal {
		return nil, false
	}
	state := limiter.keys[key]
	if state == nil {
		state = &usage{}
		limiter.keys[key] = state
	}
	if limiter.limits.MaxConnectionsPerKey > 0 && state.connections >= limiter.limits.MaxConnectionsPerKey {
		state.lastSeen = now
		return nil, false
	}

	limiter.global.connections++
	limiter.global.lastSeen = now
	state.connections++
	state.lastSeen = now
	lease := &Lease{limiter: limiter, key: key}
	return lease, true
}

func (lease *Lease) allow(messages, responseBytes, cost int64) bool {
	if lease == nil || lease.limiter == nil {
		return true
	}
	limiter := lease.limiter
	now := limiter.now()
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if lease.released {
		return false
	}

	keyUsage := limiter.keys[lease.key]
	if keyUsage == nil {
		return false
	}
	refillUsage(
		&lease.usage,
		now,
		limiter.limits.Window,
		limiter.limits.MaxMessagesPerConnection,
		limiter.limits.MaxResponseBytesPerConnection,
		limiter.limits.MaxCostPerConnection,
	)
	refillUsage(
		keyUsage,
		now,
		limiter.limits.Window,
		limiter.limits.MaxMessagesPerKey,
		limiter.limits.MaxResponseBytesPerKey,
		limiter.limits.MaxCostPerKey,
	)
	refillUsage(
		&limiter.global,
		now,
		limiter.limits.Window,
		limiter.limits.MaxMessagesGlobal,
		limiter.limits.MaxResponseBytesGlobal,
		limiter.limits.MaxCostGlobal,
	)

	checks := []struct {
		tokens float64
		delta  int64
		limit  int64
	}{
		{lease.usage.messageTokens, messages, limiter.limits.MaxMessagesPerConnection},
		{keyUsage.messageTokens, messages, limiter.limits.MaxMessagesPerKey},
		{limiter.global.messageTokens, messages, limiter.limits.MaxMessagesGlobal},
		{lease.usage.responseByteTokens, responseBytes, limiter.limits.MaxResponseBytesPerConnection},
		{keyUsage.responseByteTokens, responseBytes, limiter.limits.MaxResponseBytesPerKey},
		{limiter.global.responseByteTokens, responseBytes, limiter.limits.MaxResponseBytesGlobal},
		{lease.usage.costTokens, cost, limiter.limits.MaxCostPerConnection},
		{keyUsage.costTokens, cost, limiter.limits.MaxCostPerKey},
		{limiter.global.costTokens, cost, limiter.limits.MaxCostGlobal},
	}
	for _, check := range checks {
		if !hasTokens(check.tokens, check.delta, check.limit) {
			return false
		}
	}

	lease.usage.messageTokens -= float64(messages)
	lease.usage.responseByteTokens -= float64(responseBytes)
	lease.usage.costTokens -= float64(cost)
	lease.usage.lastSeen = now
	keyUsage.messageTokens -= float64(messages)
	keyUsage.responseByteTokens -= float64(responseBytes)
	keyUsage.costTokens -= float64(cost)
	keyUsage.lastSeen = now
	limiter.global.messageTokens -= float64(messages)
	limiter.global.responseByteTokens -= float64(responseBytes)
	limiter.global.costTokens -= float64(cost)
	limiter.global.lastSeen = now
	return true
}

func (lease *Lease) AllowMessage() bool {
	return lease.allow(1, 0, 0)
}

func (lease *Lease) AllowResponseBytes(bytes int64) bool {
	return lease.allow(0, bytes, 0)
}

func (lease *Lease) AllowCost(cost int64) bool {
	return lease.allow(0, 0, cost)
}

func (lease *Lease) Release() {
	if lease == nil || lease.limiter == nil {
		return
	}
	limiter := lease.limiter
	now := limiter.now()
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if lease.released {
		return
	}
	lease.released = true
	if limiter.global.connections > 0 {
		limiter.global.connections--
	}
	if state := limiter.keys[lease.key]; state != nil {
		if state.connections > 0 {
			state.connections--
		}
		state.lastSeen = now
	}
}
