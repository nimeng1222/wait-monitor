package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func setupTestLimiter(burst int) *Limiter {
	return New(
		WithMaxBurst(burst),
		WithWindow(time.Minute),
	)
}

func TestLimiterAllowsUnderBurst(t *testing.T) {
	l := setupTestLimiter(5)
	for i := 0; i < 5; i++ {
		allowed, _ := l.Allow("1.2.3.4")
		if !allowed {
			t.Fatalf("request %d should be allowed under burst", i+1)
		}
	}
}

func TestLimiterBlocksOverBurst(t *testing.T) {
	l := setupTestLimiter(3)
	for i := 0; i < 3; i++ {
		l.Allow("1.2.3.4")
	}
	allowed, retry := l.Allow("1.2.3.4")
	if allowed {
		t.Fatal("4th request over burst should be blocked")
	}
	if retry <= 0 {
		t.Fatal("retryAfter should be positive when blocked")
	}
}

func TestLimiterExponentialBackoff(t *testing.T) {
	l := setupTestLimiter(2)
	// 前 2 次允许
	l.Allow("1.2.3.4")
	l.Allow("1.2.3.4")
	// 第 3 次触发退避
	_, retry1 := l.Allow("1.2.3.4")
	if retry1 != defaultBaseDelay {
		t.Fatalf("first overage retry = %v, want %v", retry1, defaultBaseDelay)
	}
}

func TestLimiterMaxDelayCap(t *testing.T) {
	l := setupTestLimiter(1)
	// 模拟大量超额请求，确保延迟不超过 maxDelay
	for i := 0; i < 100; i++ {
		_, retry := l.Allow("1.2.3.4")
		if retry > defaultMaxDelay {
			t.Fatalf("retry %v exceeded maxDelay %v", retry, defaultMaxDelay)
		}
	}
}

func TestLimiterSeparatesIPs(t *testing.T) {
	l := setupTestLimiter(2)
	l.Allow("1.1.1.1")
	l.Allow("1.1.1.1")
	// 不同 IP 不应受影响
	if allowed, _ := l.Allow("2.2.2.2"); !allowed {
		t.Fatal("different IP should not be throttled")
	}
}

func TestLimiterResetClearsOneIP(t *testing.T) {
	l := setupTestLimiter(1)
	l.Allow("1.1.1.1")
	l.Allow("2.2.2.2")
	l.Reset("1.1.1.1")

	if allowed, _ := l.Allow("1.1.1.1"); !allowed {
		t.Fatal("reset IP should receive a fresh budget")
	}
	if allowed, _ := l.Allow("2.2.2.2"); allowed {
		t.Fatal("reset must not clear a different IP")
	}
}

func TestLimiterEmptyIPAllowed(t *testing.T) {
	l := setupTestLimiter(1)
	if allowed, _ := l.Allow(""); !allowed {
		t.Fatal("empty IP should be allowed (fail-open)")
	}
}

func TestLimiterPurgeExpired(t *testing.T) {
	l := setupTestLimiter(1)
	now := time.Now()
	// 注入一个过期状态
	l.mu.Lock()
	l.states["9.9.9.9"] = &ipRateState{
		windowStart: now.Add(-2 * defaultStateTTL),
		hits:        1,
		overage:     0,
		lastHit:     now.Add(-2 * defaultStateTTL),
		lockUntil:   now.Add(-2 * defaultStateTTL),
	}
	l.mu.Unlock()

	// 触发一次调用，应清理过期状态
	l.Allow("8.8.8.8")

	l.mu.Lock()
	_, exists := l.states["9.9.9.9"]
	l.mu.Unlock()
	if exists {
		t.Fatal("expired state should be purged")
	}
}

func TestMiddlewareBlocksAndSetsRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := setupTestLimiter(1)
	r := gin.New()
	r.GET("/test", l.Middleware(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 第一次允许
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest("GET", "/test", nil)
	req1.RemoteAddr = "1.2.3.4:1234"
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first request should pass, got %d", w1.Code)
	}

	// 第二次应被限流
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/test", nil)
	req2.RemoteAddr = "1.2.3.4:1234"
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("second request should be 429, got %d", w2.Code)
	}
	if w2.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After header should be set")
	}
}

func TestLimiterConcurrentSafe(t *testing.T) {
	l := setupTestLimiter(100)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.Allow("10.0.0.1")
		}()
	}
	wg.Wait() // 不 panic 即代表并发安全
}
