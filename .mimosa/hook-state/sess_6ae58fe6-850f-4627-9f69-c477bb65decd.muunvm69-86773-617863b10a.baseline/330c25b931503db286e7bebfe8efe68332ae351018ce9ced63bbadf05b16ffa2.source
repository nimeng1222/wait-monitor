package streamlimit

import (
	"sync"
	"testing"
	"time"
)

func testLimits() Limits {
	return Limits{
		Window:                        time.Minute,
		MaxConnectionsGlobal:          2,
		MaxConnectionsPerKey:          1,
		MaxMessagesPerConnection:      2,
		MaxMessagesPerKey:             3,
		MaxMessagesGlobal:             4,
		MaxResponseBytesPerConnection: 10,
		MaxResponseBytesPerKey:        15,
		MaxResponseBytesGlobal:        20,
		MaxCostPerConnection:          3,
		MaxCostPerKey:                 4,
		MaxCostGlobal:                 5,
	}
}

func TestLimiterEnforcesConnectionAndUsageDimensions(t *testing.T) {
	limiter := New(testLimits())
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return now }

	first, ok := limiter.Acquire("ip-a")
	if !ok {
		t.Fatal("expected first connection")
	}
	if _, ok := limiter.Acquire("ip-a"); ok {
		t.Fatal("expected per-key connection quota")
	}
	second, ok := limiter.Acquire("ip-b")
	if !ok {
		t.Fatal("expected second connection")
	}
	if _, ok := limiter.Acquire("ip-c"); ok {
		t.Fatal("expected global connection quota")
	}

	if !first.AllowMessage() {
		t.Fatal("expected first per-connection message token")
	}
	if !first.AllowMessage() {
		t.Fatal("expected second per-connection message token")
	}
	if first.AllowMessage() {
		t.Fatal("expected per-connection message quota to stop after two messages")
	}
	if !first.AllowResponseBytes(6) || first.AllowResponseBytes(5) {
		t.Fatal("expected per-connection response byte quota")
	}
	if !first.AllowCost(2) {
		t.Fatal("expected first cost allocation")
	}
	if first.AllowCost(2) {
		t.Fatal("expected per-connection cost quota")
	}
	if !second.AllowMessage() || !second.AllowResponseBytes(10) || !second.AllowCost(3) {
		t.Fatal("expected second connection to use remaining global quota")
	}
	if second.AllowCost(1) {
		t.Fatal("expected global cost quota")
	}

	first.Release()
	first.Release()
	if replacement, ok := limiter.Acquire("ip-a"); !ok {
		t.Fatal("expected release to free connection quota")
	} else {
		replacement.Release()
	}
	second.Release()

	now = now.Add(time.Minute)
	third, ok := limiter.Acquire("ip-c")
	if !ok || !third.AllowResponseBytes(10) || !third.AllowCost(3) {
		t.Fatal("expected usage window to reset")
	}
	third.Release()
}

func TestLimiterIsConcurrentAndReleasedLeaseFailsClosed(t *testing.T) {
	limits := testLimits()
	limits.MaxConnectionsGlobal = 100
	limits.MaxConnectionsPerKey = 100
	limits.MaxMessagesPerConnection = 100
	limits.MaxMessagesPerKey = 100
	limits.MaxMessagesGlobal = 100
	limiter := New(limits)
	lease, ok := limiter.Acquire("shared")
	if !ok {
		t.Fatal("expected lease")
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = lease.AllowMessage()
		}()
	}
	wg.Wait()
	lease.Release()
	if lease.AllowMessage() {
		t.Fatal("released lease must fail closed")
	}
}

func TestLimiterEnforcesPerKeyAndGlobalUsage(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*Limits)
		consume   func(*Lease, int64) bool
	}{
		{
			name: "messages",
			configure: func(limits *Limits) {
				limits.MaxMessagesPerKey = 3
				limits.MaxMessagesGlobal = 4
			},
			consume: func(lease *Lease, amount int64) bool {
				for range amount {
					if !lease.AllowMessage() {
						return false
					}
				}
				return true
			},
		},
		{
			name: "response bytes",
			configure: func(limits *Limits) {
				limits.MaxResponseBytesPerKey = 3
				limits.MaxResponseBytesGlobal = 4
			},
			consume: func(lease *Lease, amount int64) bool {
				return lease.AllowResponseBytes(amount)
			},
		},
		{
			name: "cost",
			configure: func(limits *Limits) {
				limits.MaxCostPerKey = 3
				limits.MaxCostGlobal = 4
			},
			consume: func(lease *Lease, amount int64) bool {
				return lease.AllowCost(amount)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := Limits{MaxConnectionsGlobal: 3, MaxConnectionsPerKey: 2}
			test.configure(&limits)
			limiter := New(limits)
			first, ok := limiter.Acquire("ip-a")
			if !ok {
				t.Fatal("expected first lease")
			}
			second, ok := limiter.Acquire("ip-a")
			if !ok {
				t.Fatal("expected second lease")
			}
			third, ok := limiter.Acquire("ip-b")
			if !ok {
				t.Fatal("expected third lease")
			}
			defer first.Release()
			defer second.Release()
			defer third.Release()

			if !test.consume(first, 2) || !test.consume(second, 1) {
				t.Fatal("expected usage up to the per-key limit")
			}
			if test.consume(second, 1) {
				t.Fatal("expected per-key quota rejection")
			}
			if !test.consume(third, 1) {
				t.Fatal("expected usage up to the global limit")
			}
			if test.consume(third, 1) {
				t.Fatal("expected global quota rejection")
			}
		})
	}
}

func TestLimiterRefillsTokensContinuously(t *testing.T) {
	limiter := New(Limits{
		Window:                   time.Minute,
		MaxConnectionsGlobal:     1,
		MaxConnectionsPerKey:     1,
		MaxMessagesPerConnection: 2,
	})
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return now }
	lease, ok := limiter.Acquire("ip-a")
	if !ok {
		t.Fatal("expected lease")
	}
	defer lease.Release()

	if !lease.AllowMessage() {
		t.Fatal("expected first message token")
	}
	if !lease.AllowMessage() {
		t.Fatal("expected second message token")
	}
	if lease.AllowMessage() {
		t.Fatal("expected initial message capacity to stop at two")
	}
	now = now.Add(30 * time.Second)
	if !lease.AllowMessage() {
		t.Fatal("expected half-window to refill one message token")
	}
	if lease.AllowMessage() {
		t.Fatal("expected continuous refill to prevent a fixed-window boundary burst")
	}
}
