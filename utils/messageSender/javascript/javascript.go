package javascript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender/factory"
)

const (
	// maxConcurrentJSAsyncOps bounds concurrent fetch/XHR/setTimeout operations
	// spawned during a single script execution (review-2026-11-30 P1-2).
	maxConcurrentJSAsyncOps = 32
)

var (
	jsExecutionTimeout           = 30 * time.Second
	jsPromisePollInterval        = 10 * time.Millisecond
	jsMemoryPollInterval         = 25 * time.Millisecond
	jsMemoryLimitBytes    uint64 = 64 << 20
	jsReadMemStats               = runtime.ReadMemStats
)

type JavaScriptSender struct {
	Addition
	runtimeMu          sync.Mutex
	vm                 *goja.Runtime
	noopProgram        *goja.Program
	scheduledCallbacks chan func() error
	execCtx            context.Context
	asyncSlots         chan struct{}
}

func (j *JavaScriptSender) GetName() string {
	return "Javascript"
}

func (j *JavaScriptSender) GetConfiguration() factory.Configuration {
	return &j.Addition
}

func (j *JavaScriptSender) Init() error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	return j.initLocked()
}

func (j *JavaScriptSender) initLocked() error {
	if j.Addition.Script == "" {
		return errors.New("JavaScript script is empty")
	}

	// 创建 JavaScript 运行时
	j.vm = goja.New()
	j.vm.SetMaxCallStackSize(1024)
	j.scheduledCallbacks = make(chan func() error, maxConcurrentJSAsyncOps)

	// 预编译一个 no-op 程序,用于驱动微任务队列
	prog, errc := goja.Compile("noop.js", "void 0", false)
	if errc == nil {
		j.noopProgram = prog
	}

	// review-2026-11-30 P1-2: deliberately do NOT enable goja_nodejs/require.
	// The default require.Registry reads arbitrary files from the host filesystem
	// (e.g. require("./data/initial-admin-credentials.json")), which breaks the
	// sandbox contract for notification scripts.

	// 注入全局对象和函数
	j.setupGlobals()

	// review-2026-11-30 P1-2: run top-level script evaluation under execution
	// timeout & memory limits so malicious top-level loops cannot hang the server.
	err := j.runWithExecutionLimits(func() error {
		_, runErr := j.vm.RunString(j.Addition.Script)
		return runErr
	})
	if err != nil {
		j.vm = nil
		j.noopProgram = nil
		j.scheduledCallbacks = nil
		return fmt.Errorf("failed to load JavaScript script: %w", err)
	}

	// 验证 sendMessage 函数是否存在
	sendMessage := j.vm.Get("sendMessage")
	if sendMessage == nil || goja.IsUndefined(sendMessage) {
		j.vm = nil
		j.noopProgram = nil
		j.scheduledCallbacks = nil
		return errors.New("sendMessage function not defined in script")
	}

	// 验证是否可调用
	if _, ok := goja.AssertFunction(sendMessage); !ok {
		j.vm = nil
		j.noopProgram = nil
		j.scheduledCallbacks = nil
		return errors.New("sendMessage is not a function")
	}

	// sendEvent 函数是可选的,不强制要求存在

	return nil
}

func (j *JavaScriptSender) Destroy() error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	j.vm = nil
	j.noopProgram = nil
	j.scheduledCallbacks = nil
	j.execCtx = nil
	j.asyncSlots = nil
	return nil
}

func (j *JavaScriptSender) SendTextMessage(message, title string) error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	return j.sendTextMessageLocked(message, title)
}

func (j *JavaScriptSender) sendTextMessageLocked(message, title string) error {
	if j.vm == nil {
		if err := j.initLocked(); err != nil {
			return err
		}
	}

	// 获取 sendMessage 函数
	sendMessageFunc, ok := goja.AssertFunction(j.vm.Get("sendMessage"))
	if !ok {
		return errors.New("sendMessage is not a callable function")
	}

	return j.runWithExecutionLimits(func() error {
		result, err := sendMessageFunc(goja.Undefined(), j.vm.ToValue(message), j.vm.ToValue(title))
		if err != nil {
			return fmt.Errorf("JavaScript error: %w", err)
		}
		return j.awaitBooleanResult(result, "sendMessage returned false")
	})
}

func (j *JavaScriptSender) SendEvent(event models.EventMessage) error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	return j.sendEventLocked(event)
}

func (j *JavaScriptSender) sendEventLocked(event models.EventMessage) error {
	if j.vm == nil {
		if err := j.initLocked(); err != nil {
			return err
		}
	}

	// 检查是否定义了 sendEvent 函数
	sendEventValue := j.vm.Get("sendEvent")
	if sendEventValue == nil || goja.IsUndefined(sendEventValue) {
		// 如果没有定义 sendEvent,则回退到使用 SendTextMessage
		return j.fallbackToTextMessageLocked(event)
	}

	sendEventFunc, ok := goja.AssertFunction(sendEventValue)
	if !ok {
		// 如果 sendEvent 不是函数,回退到 SendTextMessage
		return j.fallbackToTextMessageLocked(event)
	}

	// 将 EventMessage 转换为 JavaScript 对象
	eventJSON, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal event: %v", err)
	}

	var eventMap map[string]interface{}
	if err := json.Unmarshal(eventJSON, &eventMap); err != nil {
		return fmt.Errorf("failed to unmarshal event: %v", err)
	}

	return j.runWithExecutionLimits(func() error {
		result, err := sendEventFunc(goja.Undefined(), j.vm.ToValue(eventMap))
		if err != nil {
			return fmt.Errorf("JavaScript error: %w", err)
		}
		return j.awaitBooleanResult(result, "sendEvent returned false")
	})
}

// fallbackToTextMessage 当没有定义 sendEvent 时,回退到使用文本消息格式
func (j *JavaScriptSender) fallbackToTextMessageLocked(event models.EventMessage) error {
	// 构建简单的文本消息
	message := fmt.Sprintf("%s%s%s\nEvent: %s\nMessage: %s\nTime: %s",
		event.Emoji, event.Emoji, event.Emoji,
		event.Event,
		event.Message,
		event.Time.Format(time.RFC3339))

	// 添加客户端信息
	if len(event.Clients) > 0 {
		clientNames := make([]string, 0, len(event.Clients))
		for _, c := range event.Clients {
			name := c.Name
			if name == "" {
				name = c.UUID
			}
			clientNames = append(clientNames, name)
		}
		message = fmt.Sprintf("%s%s%s\nEvent: %s\nClients: %s\nMessage: %s\nTime: %s",
			event.Emoji, event.Emoji, event.Emoji,
			event.Event,
			clientNames,
			event.Message,
			event.Time.Format(time.RFC3339))
	}

	return j.sendTextMessageLocked(message, event.Event)
}

// runMicrotasks 安全地推动 goja 的微任务队列(例如 Promise 回调)
func (j *JavaScriptSender) runMicrotasks() error {
	if j.vm == nil {
		return nil
	}
	if err := j.drainScheduledCallbacks(); err != nil {
		return err
	}
	if j.noopProgram != nil {
		if _, err := j.vm.RunProgram(j.noopProgram); err != nil {
			return normalizeJavaScriptError(err)
		}
		return j.drainScheduledCallbacks()
	}
	// 兜底: 直接运行一段 no-op 代码
	if _, err := j.vm.RunString("void 0"); err != nil {
		return normalizeJavaScriptError(err)
	}
	return j.drainScheduledCallbacks()
}

func (j *JavaScriptSender) setupGlobals() {
	// 注入 console.log
	console := j.vm.NewObject()
	console.Set("log", func(call goja.FunctionCall) goja.Value {
		var args []interface{}
		for _, arg := range call.Arguments {
			args = append(args, arg.Export())
		}
		fmt.Println(args...)
		return goja.Undefined()
	})
	console.Set("error", func(call goja.FunctionCall) goja.Value {
		fmt.Print("Error: ")
		for i, arg := range call.Arguments {
			if i > 0 {
				fmt.Print(" ")
			}
			fmt.Print(arg.Export())
		}
		fmt.Println()
		return goja.Undefined()
	})
	j.vm.Set("console", console)

	// 注入 fetch API
	j.vm.Set("fetch", j.createFetchFunction())

	// 注入 XMLHttpRequest (xhr)
	j.vm.Set("XMLHttpRequest", j.createXHRConstructor())

	// 注入 setTimeout
	j.vm.Set("setTimeout", func(call goja.FunctionCall) goja.Value {
		callback := call.Argument(0)
		if _, ok := goja.AssertFunction(callback); !ok {
			return goja.Undefined()
		}
		delay := call.Argument(1).ToInteger()
		if delay < 0 {
			delay = 0
		}
		// review-2026-11-30 P1-2: bound concurrent timers and tie them to the
		// active execution context so they terminate immediately on timeout/return.
		ctx := j.currentExecContext()
		slots := j.currentAsyncSlots()
		callbacks := j.scheduledCallbacks
		if !tryAcquireAsyncSlot(slots) {
			return goja.Undefined()
		}

		go func() {
			defer releaseAsyncSlot(slots)
			timer := time.NewTimer(time.Duration(delay) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if callbacks == nil || ctx.Err() != nil {
				return
			}
			enqueueVMCallback(callbacks, func() error {
				if ctx.Err() != nil {
					return nil
				}
				fn, ok := goja.AssertFunction(callback)
				if !ok {
					return nil
				}
				_, err := fn(goja.Undefined())
				return err
			})
		}()

		return goja.Undefined()
	})

	// 注入 Promise 构造函数
	j.vm.RunString(`
		if (typeof Promise === 'undefined') {
			// Promise polyfill 会由 goja 自动提供
		}
	`)
}

func (j *JavaScriptSender) awaitBooleanResult(result goja.Value, falseMessage string) error {
	if promise, ok := result.Export().(*goja.Promise); ok {
		ticker := time.NewTicker(jsPromisePollInterval)
		defer ticker.Stop()

		for {
			if err := j.runMicrotasks(); err != nil {
				return err
			}

			switch promise.State() {
			case goja.PromiseStateFulfilled:
				if !promise.Result().ToBoolean() {
					return errors.New(falseMessage)
				}
				return nil
			case goja.PromiseStateRejected:
				return fmt.Errorf("promise rejected: %v", promise.Result())
			}

			<-ticker.C
		}
	}

	if result.ToBoolean() {
		return nil
	}
	return errors.New(falseMessage)
}

func (j *JavaScriptSender) runWithExecutionLimits(run func() error) error {
	if j.vm == nil {
		return errors.New("JavaScript runtime is not initialized")
	}

	// review-2026-11-30 P1-2: attach a per-execution context and bounded async slot
	// pool so all fetch/XHR/setTimeout activity is capped and canceled when the
	// execution finishes or times out.
	execCtx, cancelExec := context.WithCancel(context.Background())
	prevCtx := j.execCtx
	prevSlots := j.asyncSlots
	prevCallbacks := j.scheduledCallbacks
	j.execCtx = execCtx
	j.asyncSlots = make(chan struct{}, maxConcurrentJSAsyncOps)
	j.scheduledCallbacks = make(chan func() error, maxConcurrentJSAsyncOps)
	defer func() {
		cancelExec()
		j.execCtx = prevCtx
		j.asyncSlots = prevSlots
		j.scheduledCallbacks = prevCallbacks
	}()

	stop := make(chan struct{})
	done := make(chan struct{})
	baselineAlloc := currentJSMemoryAlloc()

	go func() {
		defer close(done)

		timeout := time.NewTimer(jsExecutionTimeout)
		defer timeout.Stop()

		var memoryTicker *time.Ticker
		var memoryTick <-chan time.Time
		if jsMemoryLimitBytes > 0 {
			memoryTicker = time.NewTicker(jsMemoryPollInterval)
			defer memoryTicker.Stop()
			memoryTick = memoryTicker.C
		}

		for {
			select {
			case <-stop:
				return
			case <-timeout.C:
				cancelExec()
				j.vm.Interrupt(fmt.Errorf("JavaScript execution timeout after %s", jsExecutionTimeout))
				return
			case <-memoryTick:
				if jsMemoryLimitExceeded(baselineAlloc, currentJSMemoryAlloc()) {
					cancelExec()
					j.vm.Interrupt(fmt.Errorf("JavaScript memory limit exceeded (%d bytes)", jsMemoryLimitBytes))
					return
				}
			}
		}
	}()

	err := func() (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("JavaScript panic: %v", recovered)
			}
		}()
		return run()
	}()

	close(stop)
	<-done
	j.vm.ClearInterrupt()
	return normalizeJavaScriptError(err)
}

func (j *JavaScriptSender) currentExecContext() context.Context {
	if j.execCtx != nil {
		return j.execCtx
	}
	return context.Background()
}

func (j *JavaScriptSender) currentAsyncSlots() chan struct{} {
	return j.asyncSlots
}

func tryAcquireAsyncSlot(slots chan struct{}) bool {
	if slots == nil {
		return true
	}
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func releaseAsyncSlot(slots chan struct{}) {
	if slots == nil {
		return
	}
	select {
	case <-slots:
	default:
	}
}

func (j *JavaScriptSender) drainScheduledCallbacks() error {
	if j.scheduledCallbacks == nil {
		return nil
	}

	for {
		select {
		case callback := <-j.scheduledCallbacks:
			if callback != nil {
				if err := callback(); err != nil {
					return normalizeJavaScriptError(err)
				}
			}
		default:
			return nil
		}
	}
}

func enqueueVMCallback(queue chan func() error, callback func() error) {
	if queue == nil || callback == nil {
		return
	}
	select {
	case queue <- callback:
	default:
	}
}

func currentJSMemoryAlloc() uint64 {
	var stats runtime.MemStats
	jsReadMemStats(&stats)
	return stats.Alloc
}

func jsMemoryLimitExceeded(baseline, current uint64) bool {
	if jsMemoryLimitBytes == 0 || current < baseline {
		return false
	}
	return current-baseline > jsMemoryLimitBytes
}

func normalizeJavaScriptError(err error) error {
	if err == nil {
		return nil
	}

	var interrupted *goja.InterruptedError
	if !errors.As(err, &interrupted) {
		return err
	}

	if wrapped := interrupted.Unwrap(); wrapped != nil {
		return wrapped
	}
	if value := interrupted.Value(); value != nil {
		if valueErr, ok := value.(error); ok {
			return valueErr
		}
		return fmt.Errorf("JavaScript interrupted: %v", value)
	}
	return err
}

func init() {
	factory.RegisterMessageSender(func() factory.IMessageSender {
		return &JavaScriptSender{}
	})
}

// 确保实现了 IMessageSender 接口
var _ factory.IMessageSender = (*JavaScriptSender)(nil)
