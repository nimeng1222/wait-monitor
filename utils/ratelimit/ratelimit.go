// Package ratelimit provides a lightweight, in-memory IP-based rate limiter
// using a sliding-window counter with exponential backoff on repeated hits.
//
// 设计目标：
//   - 保护公开（未认证）端点免受高频抓取/滥用。
//   - 复用 login.go 已验证的指数退避模式（stateTTL + baseDelay + maxDelay）。
//   - 不引入外部依赖（如 redis），适合单实例部署；多实例场景需后续扩展。
//
// 限流策略：
//   - 滑动窗口内允许 maxBurst 次请求/分钟（默认 60）。
//   - 超过 burst 后进入指数退避锁定（baseDelay << (overage-1)，上限 maxDelay）。
//   - 状态 30 分钟无活动自动过期清理。
package ratelimit

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 默认配置：保护公开监控数据端点。
const (
	defaultStateTTL         = 30 * time.Minute
	defaultBaseDelay        = 1 * time.Second
	defaultMaxDelay         = 5 * time.Minute
	defaultFailureThreshold = 3
	defaultMaxBurst         = 60 // 每窗口内最大请求数
	defaultWindow           = 1 * time.Minute
)

// ipRateState 记录单个 IP 的限流状态。
type ipRateState struct {
	// 滑动窗口计数（用于 burst 控制）
	windowStart time.Time
	hits        int
	// 退避锁定（超阈值后激活）
	overage   int
	lastHit   time.Time
	lockUntil time.Time
}

// Limiter 是一个可配置的 IP 限流器。
type Limiter struct {
	mu               sync.Mutex
	nextCleanup      time.Time
	states           map[string]*ipRateState
	now              func() time.Time
	stateTTL         time.Duration
	baseDelay        time.Duration
	maxDelay         time.Duration
	failureThreshold int
	maxBurst         int
	window           time.Duration
}

// Option 配置 Limiter。
type Option func(*Limiter)

// WithMaxBurst 设置窗口内最大请求数。
func WithMaxBurst(n int) Option {
	return func(l *Limiter) {
		if n > 0 {
			l.maxBurst = n
		}
	}
}

// WithWindow 设置滑动窗口长度。
func WithWindow(d time.Duration) Option {
	return func(l *Limiter) {
		if d > 0 {
			l.window = d
		}
	}
}

// New 创建一个默认配置的 IP 限流器。
func New(opts ...Option) *Limiter {
	l := &Limiter{
		states:           map[string]*ipRateState{},
		now:              time.Now,
		stateTTL:         defaultStateTTL,
		baseDelay:        defaultBaseDelay,
		maxDelay:         defaultMaxDelay,
		failureThreshold: defaultFailureThreshold,
		maxBurst:         defaultMaxBurst,
		window:           defaultWindow,
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// currentDelay 计算当前应等待的延迟（0 表示不限流）。
func (l *Limiter) currentDelay(s *ipRateState, now time.Time) time.Duration {
	if s == nil || !s.lockUntil.After(now) {
		return 0
	}
	return s.lockUntil.Sub(now)
}

// Allow 检查 ip 是否被限流；若允许则记录一次命中，返回 true。
// 若被限流返回 false 和应等待的剩余时间。
func (l *Limiter) Allow(ip string) (allowed bool, retryAfter time.Duration) {
	if ip == "" {
		return true, 0 // 无 IP（罕见）放行，避免误伤
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// 清理过期状态（惰性清理，每次调用扫一遍但 map 通常较小）
	// review-2026-09-20 performance: sweep at most once a minute; bound distinct callers.
	if !now.Before(l.nextCleanup) {
		l.purgeExpired(now)
		l.nextCleanup = now.Add(time.Minute)
	}

	s, ok := l.states[ip]
	if !ok {
		if len(l.states) >= 65536 {
			return false, time.Minute
		}
		s = &ipRateState{}
		l.states[ip] = s
	}

	// 检查是否仍在锁定窗口内
	if delay := l.currentDelay(s, now); delay > 0 {
		return false, delay
	}

	// 滑动窗口 burst 控制
	if now.Sub(s.windowStart) >= l.window {
		s.windowStart = now
		s.hits = 0
	}
	s.hits++
	s.lastHit = now

	// 超过 burst 阈值，进入退避
	if s.hits > l.maxBurst {
		s.overage = s.hits - l.maxBurst
		delay := l.baseDelay << (s.overage - 1)
		if delay > l.maxDelay {
			delay = l.maxDelay
		}
		if delay < l.baseDelay {
			delay = l.baseDelay
		}
		s.lockUntil = now.Add(delay)
		return false, delay
	}

	return true, 0
}

// purgeExpired 清理长期无活动的状态。
func (l *Limiter) purgeExpired(now time.Time) {
	for ip, s := range l.states {
		if s == nil {
			delete(l.states, ip)
			continue
		}
		if now.Sub(s.lastHit) > l.stateTTL && !s.lockUntil.After(now) {
			delete(l.states, ip)
		}
	}
}

// ResetForTests 重置所有状态（仅测试用）。
func (l *Limiter) ResetForTests() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.states = map[string]*ipRateState{}
	l.nextCleanup = time.Time{}
}

// Reset clears one caller's history after a successful credential exchange.
func (l *Limiter) Reset(ip string) {
	if ip == "" {
		return
	}
	l.mu.Lock()
	delete(l.states, ip)
	l.mu.Unlock()
}

// Middleware 返回一个 gin 中间件，对每个 IP 限流。
// 被限流时返回 429 Too Many Requests 并设置 Retry-After 头。
func (l *Limiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 已认证的 admin 请求不受公开端点限流影响（admin 路由在独立 group）
		// 这里仅保护公开端点，所有到达此中间件的请求都按 IP 限流。
		allowed, retryAfter := l.Allow(c.ClientIP())
		if !allowed {
			seconds := int(retryAfter.Round(time.Second).Seconds())
			if seconds < 1 {
				seconds = 1
			}
			c.Header("Retry-After", strconv.Itoa(seconds))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"code":    429,
				"message": "Too many requests, please retry later",
			})
			return
		}
		c.Next()
	}
}
