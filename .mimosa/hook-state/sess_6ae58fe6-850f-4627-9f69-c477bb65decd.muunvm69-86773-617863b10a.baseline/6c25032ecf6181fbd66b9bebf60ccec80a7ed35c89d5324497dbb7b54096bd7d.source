package ws

import (
	"sync"
	"testing"
)

// TestNewSafeConnIDIsMonotonicAndUnique 验证 review C2：原实现用 time.Now().UnixNano()
// 可能在同纳秒内碰撞；改为 atomic.Int64 全局递增后，ID 必须单调递增且全唯一。
func TestNewSafeConnIDIsMonotonicAndUnique(t *testing.T) {
	// 记录起始 counter，验证后续 ID 严格大于它（单调性）。
	startID := connIDCounter.Load()

	const n = 1000
	ids := make([]int64, n)
	for i := 0; i < n; i++ {
		// conn 参数对 ID 生成无关，传 nil。
		sc := NewSafeConn(nil)
		ids[i] = sc.ID
	}

	seen := make(map[int64]struct{}, n)
	for i, id := range ids {
		if id <= startID {
			t.Fatalf("ids[%d]=%d not greater than start counter %d (not monotonic)", i, id, startID)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate ID detected: %d appears more than once (collision)", id)
		}
		seen[id] = struct{}{}
	}
}

// TestNewSafeConnIDConcurrentUnique 验证并发场景下的唯一性（review C2 的核心场景）。
func TestNewSafeConnIDConcurrentUnique(t *testing.T) {
	const goroutines = 100
	const perGoroutine = 100

	var mu sync.Mutex
	allIDs := make(map[int64]struct{}, goroutines*perGoroutine)
	var wg sync.WaitGroup
	start := make(chan struct{})

	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			localIDs := make([]int64, perGoroutine)
			<-start
			for i := 0; i < perGoroutine; i++ {
				sc := NewSafeConn(nil)
				localIDs[i] = sc.ID
			}
			mu.Lock()
			for _, id := range localIDs {
				allIDs[id] = struct{}{}
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	want := goroutines * perGoroutine
	if len(allIDs) != want {
		t.Fatalf("expected %d unique IDs across concurrent NewSafeConn calls, got %d (collision occurred)", want, len(allIDs))
	}
}
