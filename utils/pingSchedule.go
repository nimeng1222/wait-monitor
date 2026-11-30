package utils

import (
	"context"
	"sync"
	"time"

	"github.com/wait/wait/database/models"
	"github.com/wait/wait/ws"
)

// PingTaskManager 管理定时器和任务
type PingTaskManager struct {
	mu         sync.Mutex
	baseCtx    context.Context
	cancelFunc context.CancelFunc
	tasks      map[int][]models.PingTask
}

var manager = &PingTaskManager{
	tasks: make(map[int][]models.PingTask),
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

	// 按Interval分组任务
	taskGroups := make(map[int][]models.PingTask)
	for _, task := range pingTasks {
		if task.Interval <= 0 {
			continue
		}
		taskGroups[task.Interval] = append(taskGroups[task.Interval], task)
	}

	// 为每个唯一的Interval创建协程
	for interval, tasks := range taskGroups {
		m.tasks[interval] = tasks
		go m.runPreciseLoop(ctx, time.Duration(interval)*time.Second, tasks)
	}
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

func (m *PingTaskManager) runPreciseLoop(ctx context.Context, interval time.Duration, tasks []models.PingTask) {
	// Start the first timer.
	timer := time.NewTimer(interval)

	// This will be the reference point for all future ticks.
	// By adding the interval to this time, we avoid accumulating execution delays.
	nextTick := time.Now().Add(interval)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			onlineClients := ws.GetConnectedClients()
			for _, task := range tasks {
				go executePingTask(ctx, task, onlineClients)
			}

			var wait time.Duration
			nextTick, wait = nextPingTick(nextTick, time.Now(), interval)
			timer.Reset(wait)

		case <-ctx.Done():
			return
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
