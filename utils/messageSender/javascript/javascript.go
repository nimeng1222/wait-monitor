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
	// review-2026-12-10: cap console output bytes and setTimeout delay per invocation.
	maxJSConsoleBytes   = 16 << 10 // 16 KiB
	maxJSTimeoutMillis  = 300_000  // 5 minutes; prevents time.Duration overflow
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
	runtimeMu             sync.Mutex
	vm                    *goja.Runtime
	scriptProgram         *goja.Program
	compiledScriptSource  string
	noopProgram           *goja.Program
	scheduledCallbacks    chan func() error
	execCtx               context.Context
	asyncSlots            chan struct{}
	consoleBytesRemaining int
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
	// Validate script syntax, top-level execution limits, and presence of sendMessage
	// in an isolated fresh VM that is torn down immediately after Init().
	return j.withFreshRuntimeLocked(func() error { return nil })
}

// withFreshRuntimeLocked creates a brand-new *goja.Runtime for each invocation
// (review-2026-12-10), preventing cross-invocation heap leaks or poisoned VM state,
// evaluates the user script under execution limits, verifies sendMessage exists,
// invokes fn, and tears down all per-invocation runtime references before returning.
func (j *JavaScriptSender) withFreshRuntimeLocked(fn func() error) error {
	if j.Addition.Script == "" {
		return errors.New("JavaScript script is empty")
	}
	if j.scriptProgram == nil || j.compiledScriptSource != j.Addition.Script {
		compiled, err := goja.Compile("script.js", j.Addition.Script, false)
		if err != nil {
			return fmt.Errorf("failed to compile JavaScript script: %w", err)
		}
		j.scriptProgram = compiled
		j.compiledScriptSource = j.Addition.Script
	}
	if j.noopProgram == nil {
		if prog, errc := goja.Compile("noop.js", "void 0", false); errc == nil {
			j.noopProgram = prog
		}
	}

	j.vm = goja.New()
	j.vm.SetMaxCallStackSize(1024)
	j.scheduledCallbacks = make(chan func() error, maxConcurrentJSAsyncOps)
	j.consoleBytesRemaining = maxJSConsoleBytes
	defer func() {
		j.vm = nil
		j.scheduledCallbacks = nil
		j.execCtx = nil
		j.asyncSlots = nil
		j.consoleBytesRemaining = 0
	}()

	// review-2026-11-30 P1-2: deliberately do NOT enable goja_nodejs/require.
	j.setupGlobals()

	// review-2026-11-30 P1-2: run top-level script evaluation under execution
	// timeout & memory limits so malicious top-level loops cannot hang the server.
	err := j.runWithExecutionLimits(func() error {
		_, runErr := j.vm.RunProgram(j.scriptProgram)
		return runErr
	})
	if err != nil {
		return fmt.Errorf("failed to load JavaScript script: %w", err)
	}

	sendMessage := j.vm.Get("sendMessage")
	if sendMessage == nil || goja.IsUndefined(sendMessage) {
		return errors.New("sendMessage function not defined in script")
	}
	if _, ok := goja.AssertFunction(sendMessage); !ok {
		return errors.New("sendMessage is not a function")
	}

	if fn == nil {
		return nil
	}
	return fn()
}

func (j *JavaScriptSender) Destroy() error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	j.vm = nil
	j.scriptProgram = nil
	j.compiledScriptSource = ""
	j.noopProgram = nil
	j.scheduledCallbacks = nil
	j.execCtx = nil
	j.asyncSlots = nil
	j.consoleBytesRemaining = 0
	return nil
}

func (j *JavaScriptSender) SendTextMessage(message, title string) error {
	j.runtimeMu.Lock()
	defer j.runtimeMu.Unlock()
	return j.withFreshRuntimeLocked(func() error {
		return j.invokeSendMessageOnCurrentVMLocked(message, title)
	})
}

func (j *JavaScriptSender) invokeSendMessageOnCurrentVMLocked(message, title string) error {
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
	return j.withFreshRuntimeLocked(func() error {
		return j.invokeSendEventOnCurrentVMLocked(event)
	})
}

func (j *JavaScriptSender) invokeSendEventOnCurrentVMLocked(event models.EventMessage) error {
	// 检查是否定义了 sendEvent 函数
	sendEventValue := j.vm.Get("sendEvent")
	if sendEventValue == nil || goja.IsUndefined(sendEventValue) {
		return j.fallbackToTextMessageLocked(event)
	}

	sendEventFunc, ok := goja.AssertFunction(sendEventValue)
	if !ok {
		return j.fallbackToTextMessageLocked(event)
	}

	// 将 EventMessage 转换为 JavaScript 对象（models.Client.Token 已标记 json:"-"）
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

	return j.invokeSendMessageOnCurrentVMLocked(message, event.Event)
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

func (j *JavaScriptSender) writeConsoleOutput(prefix string, args []goja.Value) {
	if j.consoleBytesRemaining <= 0 {
		return
	}
	parts := make([]any, 0, len(args))
	for _, arg := range args {
		parts = append(parts, arg.Export())
	}
	line := prefix + fmt.Sprintln(parts...)
	if len(line) > j.consoleBytesRemaining {
		line = line[:j.consoleBytesRemaining] + "\n"
		j.consoleBytesRemaining = 0
	} else {
		j.consoleBytesRemaining -= len(line)
	}
	fmt.Print(line)
}

func (j *JavaScriptSender) setupGlobals() {
	// 注入 console.log / console.error（按单次执行预算限流输出字节数，review-2026-12-10）
	console := j.vm.NewObject()
	console.Set("log", func(call goja.FunctionCall) goja.Value {
		j.writeConsoleOutput("", call.Arguments)
		return goja.Undefined()
	})
	console.Set("error", func(call goja.FunctionCall) goja.Value {
		j.writeConsoleOutput("Error: ", call.Arguments)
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
		// review-2026-12-10: clamp delay to prevent time.Duration int64 overflow.
		if delay > maxJSTimeoutMillis {
			delay = maxJSTimeoutMillis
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
