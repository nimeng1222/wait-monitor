package utils

import (
	"context"
	"sync"
	"time"

	"github.com/wait/wait/database/models"
	"github.com/wait/wait/ws"
)

const (
	// review-2026-12-10: bound concurrent ping dispatch workers and use a single
	// scheduler goroutine across all intervals so distinct task intervals cannot
	// spawn unbounded goroutines.
	maxConcurrentPingExecutions = 64
	minPingScheduleIntervalSec  = 1
)

// PingTaskManager 管理定时器和任务
type PingTaskManager struct {
	mu         sync.Mutex
	baseCtx    context.Context
	cancelFunc context.CancelFunc
	tasks      map[int][]models.PingTask
	execSlots  chan struct{}
}

var manager = &PingTaskManager{
	tasks:     make(map[int][]models.PingTask),
	execSlots: make(chan struct{}, maxConcurrentPingExecutions),
}

func (m *PingTaskManager) ensureExecSlotsLocked() chan struct{} {
	if m.execSlots == nil {
		m.execSlots = make(chan struct{}, maxConcurrentPingExecutions)
	}
	return m.execSlots
}

// SetBaseContext binds the manager's reload contexts to a parent shutdown
// context so all ping scheduler loops exit cleanly on shutdown. review-2026-11-30
func (m *PingTaskManager) SetBaseContext(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseCtx = ctx
}

// Stop cancels all active ping scheduler loops. review-2026-11-30
func (m *PingTaskManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelFunc != nil {
		m.cancelFunc()
		m.cancelFunc = nil
	}
	m.tasks = make(map[int][]models.PingTask)
}

// Reload 重载时间表
func (m *PingTaskManager) Reload(pingTasks []models.PingTask) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.cancelFunc != nil {
		m.cancelFunc()
		m.cancelFunc = nil
	}
	parent := m.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		m.tasks = make(map[int][]models.PingTask)
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	m.cancelFunc = cancel

	m.tasks = make(map[int][]models.PingTask)
	slots := m.ensureExecSlotsLocked()

	// 按Interval分组任务
	taskGroups := make(map[int][]models.PingTask)
	for _, task := range pingTasks {
		if task.Interval < minPingScheduleIntervalSec {
			continue
		}
		taskGroups[task.Interval] = append(taskGroups[task.Interval], task)
	}
	for interval, group := range taskGroups {
		m.tasks[interval] = group
	}
	if len(taskGroups) == 0 {
		return nil
	}

	// Single scheduler loop drives all distinct intervals with one timer,
	// dispatching tasks through the bounded execSlots semaphore. review-2026-12-10
	go m.runScheduleLoop(ctx, taskGroups, slots)
	return nil
}

// nextPingTick computes the next scheduled tick and sleep duration.
// If host suspend or a long pause pushed nextTick into the past (wait <= 0),
// resync from now instead of firing a tight catch-up storm. review-2026-11-30
func nextPingTick(prevNext, now time.Time, interval time.Duration) (nextTick time.Time, wait time.Duration) {
	nextTick = prevNext.Add(interval)
	wait = nextTick.Sub(now)
	if wait <= 0 {
		nextTick = now.Add(interval)
		wait = interval
	}
	return nextTick, wait
}

func (m *PingTaskManager) runScheduleLoop(ctx context.Context, taskGroups map[int][]models.PingTask, slots chan struct{}) {
	now := time.Now()
	nextTicks := make(map[int]time.Time, len(taskGroups))
	for intervalSec := range taskGroups {
		nextTicks[intervalSec] = now.Add(time.Duration(intervalSec) * time.Second)
	}

	nearestWait := func(current time.Time) time.Duration {
		var minWait time.Duration
		first := true
		for _, ts := range nextTicks {
			w := ts.Sub(current)
			if w < 0 {
				w = 0
			}
			if first || w < minWait {
				minWait = w
				first = false
			}
		}
		return minWait
	}

	timer := time.NewTimer(nearestWait(now))
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			tickNow := time.Now()
			var dueTasks []models.PingTask
			for intervalSec, group := range taskGroups {
				if !nextTicks[intervalSec].After(tickNow) {
					dueTasks = append(dueTasks, group...)
					next, _ := nextPingTick(nextTicks[intervalSec], tickNow, time.Duration(intervalSec)*time.Second)
					nextTicks[intervalSec] = next
				}
			}
			if len(dueTasks) > 0 {
				onlineClients := ws.GetConnectedClients()
				for _, task := range dueTasks {
					t := task
					select {
					case slots <- struct{}{}:
						go func() {
							defer func() { <-slots }()
							executePingTask(ctx, t, onlineClients)
						}()
					case <-ctx.Done():
						return
					}
				}
			}
			timer.Reset(nearestWait(time.Now()))
		}
	}
}

// executePingTask 执行单个PingTask
func executePingTask(ctx context.Context, task models.PingTask, onlineClients map[string]*ws.SafeConn) {
	var message struct {
		TaskID  uint   `json:"ping_task_id"`
		Message string `json:"message"`
		Type    string `json:"ping_type"`
		Target  string `json:"ping_target"`
	}

	message.Message = "ping"
	message.TaskID = task.Id
	message.Type = task.Type
	message.Target = task.Target

	for _, clientUUID := range task.Clients {
		select {
		case <-ctx.Done():
			// Context was canceled, stop sending pings.
			return
		default:
			// Context is still active, continue.
		}

		if conn, exists := onlineClients[clientUUID]; exists && conn != nil {
			if err := conn.WriteJSON(message); err != nil {
				continue
			}
		}
	}
}

// ReloadPingSchedule 加载或重载时间表
func ReloadPingSchedule(pingTasks []models.PingTask) error {
	return manager.Reload(pingTasks)
}

// SetPingScheduleContext binds ping scheduler reloads to the server shutdown context.
// review-2026-11-30
func SetPingScheduleContext(ctx context.Context) {
	manager.SetBaseContext(ctx)
}

// StopPingSchedule stops all running ping scheduler goroutines. review-2026-11-30
func StopPingSchedule() {
	manager.Stop()
}
