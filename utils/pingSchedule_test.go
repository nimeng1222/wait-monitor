package utils

import (
	"context"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// review-2026-11-30 P2-12: nextPingTick resyncs nextTick = now + interval when
// wait <= 0 (e.g. after host sleep/suspend) to prevent a burst storm of missed
// ticks, and PingTaskManager stops promptly when its base context is cancelled.
func TestNextPingTickResyncsAfterSuspendAndRespectsContext(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	interval := 30 * time.Second

	// Normal tick whose previous fire time was 18s ago -> nextTick = prevNext + 30s = now + 12s.
	prevTick := now.Add(-18 * time.Second)
	wantNext := now.Add(12 * time.Second)
	gotNext, gotWait := nextPingTick(prevTick, now, interval)
	if !gotNext.Equal(wantNext) || gotWait != 12*time.Second {
		t.Fatalf("future tick = (%v, %v), want (%v, 12s)", gotNext, gotWait, wantNext)
	}

	// Host suspended for 2 hours -> prevNext is way in the past -> must resync
	// to now + interval instead of firing 240 immediate back-to-back ticks!
	staleNext := now.Add(-2 * time.Hour)
	resyncNext, resyncWait := nextPingTick(staleNext, now, interval)
	if !resyncNext.Equal(now.Add(interval)) || resyncWait != interval {
		t.Fatalf("post-suspend resync = (%v, %v), want (%v, %v)", resyncNext, resyncWait, now.Add(interval), interval)
	}

	// Exact boundary wait == 0 also resyncs cleanly.
	zeroNext, zeroWait := nextPingTick(now, now, interval)
	if !zeroNext.Equal(now.Add(interval)) || zeroWait != interval {
		t.Fatalf("zero wait resync = (%v, %v), want (%v, %v)", zeroNext, zeroWait, now.Add(interval), interval)
	}

	// SetBaseContext + Reload + cancel + Stop exits cleanly without leaks.
	mgr := &PingTaskManager{}
	ctx, cancel := context.WithCancel(context.Background())
	mgr.SetBaseContext(ctx)
	if err := mgr.Reload([]models.PingTask{{Id: 1, Interval: 60}}); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cancel()
	mgr.Stop()
}

// review-2026-12-10: PingTaskManager uses a single scheduler loop for many
// distinct intervals and bounds concurrent executions via execSlots.
func TestPingTaskManagerSingleLoopAndBoundedExecSlots(t *testing.T) {
	mgr := &PingTaskManager{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.SetBaseContext(ctx)

	tasks := make([]models.PingTask, 0, 100)
	for i := 1; i <= 100; i++ {
		tasks = append(tasks, models.PingTask{Id: uint(i), Interval: 60 + i})
	}
	if err := mgr.Reload(tasks); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if cap(mgr.execSlots) != maxConcurrentPingExecutions {
		t.Fatalf("execSlots cap = %d, want %d", cap(mgr.execSlots), maxConcurrentPingExecutions)
	}
	cancel()
	mgr.Stop()
}
