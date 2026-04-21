package config

import (
	"sync"
	"testing"
	"time"
)

func TestPublishEventRecoversFromSubscriberPanic(t *testing.T) {
	subscribersMu.Lock()
	origSubs := subscribers
	subscribers = nil
	subscribersMu.Unlock()
	defer func() {
		subscribersMu.Lock()
		subscribers = origSubs
		subscribersMu.Unlock()
	}()

	var called sync.WaitGroup
	called.Add(1)

	Subscribe(func(event ConfigEvent) {
		panic("test panic")
	})
	Subscribe(func(event ConfigEvent) {
		defer called.Done()
	})

	publishEvent(map[string]any{"k": "old"}, map[string]any{"k": "new"})

	done := make(chan struct{})
	go func() {
		called.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second subscriber was not called; panic in first subscriber may have propagated")
	}
}
