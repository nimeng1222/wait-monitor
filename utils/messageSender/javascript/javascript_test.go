package javascript

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

func TestJavaScriptSenderSupportsSetTimeoutPromise(t *testing.T) {
	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					return new Promise((resolve) => {
						setTimeout(() => resolve(true), 0);
					});
				}
			`,
		},
	}
	defer sender.Destroy()

	if err := sender.SendTextMessage("hello", "title"); err != nil {
		t.Fatalf("expected setTimeout promise to resolve, got %v", err)
	}
}

func TestJavaScriptSenderSerializesConcurrentSendAndDestroy(t *testing.T) {
	sender := &JavaScriptSender{Addition: Addition{Script: `
		function sendMessage() {
			return new Promise((resolve) => setTimeout(() => resolve(true), 0));
		}
		function sendEvent() {
			return new Promise((resolve) => setTimeout(() => resolve(true), 0));
		}
	`}}
	defer sender.Destroy()

	var wg sync.WaitGroup
	errorsCh := make(chan error, 24)
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			errorsCh <- sender.SendTextMessage("hello", "title")
		}()
		go func() {
			defer wg.Done()
			errorsCh <- sender.SendEvent(models.EventMessage{Event: "test", Time: time.Now()})
		}()
		go func() {
			defer wg.Done()
			errorsCh <- sender.Destroy()
		}()
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatalf("concurrent operation failed: %v", err)
		}
	}
}

func TestJavaScriptSenderFetchAndXHRCallbacksReturnToOwner(t *testing.T) {
	tests := []struct {
		name   string
		script string
	}{
		{
			name: "fetch rejection",
			script: `
				function sendMessage() {
					return fetch("file:///etc/passwd").then(() => false, () => true);
				}
			`,
		},
		{
			name: "xhr error callback",
			script: `
				function sendMessage() {
					return new Promise((resolve) => {
						const xhr = new XMLHttpRequest();
						xhr.onerror = () => resolve(true);
						xhr.open("GET", "file:///etc/passwd", true);
						xhr.send();
					});
				}
			`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &JavaScriptSender{Addition: Addition{Script: tt.script}}
			defer sender.Destroy()
			if err := sender.SendTextMessage("hello", "title"); err != nil {
				t.Fatalf("send failed: %v", err)
			}
		})
	}
}

func TestJavaScriptSenderInterruptsInfiniteLoop(t *testing.T) {
	originalTimeout := jsExecutionTimeout
	originalMemoryLimit := jsMemoryLimitBytes
	t.Cleanup(func() {
		jsExecutionTimeout = originalTimeout
		jsMemoryLimitBytes = originalMemoryLimit
	})

	jsExecutionTimeout = 50 * time.Millisecond
	jsMemoryLimitBytes = 0

	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					while (true) {}
				}
			`,
		},
	}
	defer sender.Destroy()

	err := sender.SendTextMessage("hello", "title")
	if err == nil {
		t.Fatal("expected infinite loop to be interrupted")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

func TestJSMemoryLimitExceededUsesRelativeAlloc(t *testing.T) {
	originalLimit := jsMemoryLimitBytes
	t.Cleanup(func() {
		jsMemoryLimitBytes = originalLimit
	})

	jsMemoryLimitBytes = 8
	if jsMemoryLimitExceeded(100, 107) {
		t.Fatal("expected allocation below delta limit to be allowed")
	}
	if !jsMemoryLimitExceeded(100, 109) {
		t.Fatal("expected allocation above delta limit to be rejected")
	}
	if jsMemoryLimitExceeded(100, 99) {
		t.Fatal("expected lower current allocation to be ignored")
	}
}

// TestJavaScriptSenderRejectsRequireHostFileRead verifies review-2026-11-30 P1-2:
// notification scripts must not have access to Node's require() loader, which
// previously allowed reading arbitrary JSON/JS files from the host filesystem.
func TestJavaScriptSenderRejectsRequireHostFileRead(t *testing.T) {
	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					const creds = require("./data/initial-admin-credentials.json");
					return !!creds;
				}
			`,
		},
	}
	defer sender.Destroy()

	err := sender.SendTextMessage("hello", "title")
	if err == nil {
		t.Fatal("expected require() call to be rejected")
	}
	if !strings.Contains(err.Error(), "require") {
		t.Fatalf("expected error referencing require, got %v", err)
	}
}

// TestJavaScriptSenderInterruptsTopLevelInfiniteLoop verifies review-2026-11-30 P1-2:
// top-level script evaluation runs inside runWithExecutionLimits and cannot hang Init().
func TestJavaScriptSenderInterruptsTopLevelInfiniteLoop(t *testing.T) {
	originalTimeout := jsExecutionTimeout
	originalMemoryLimit := jsMemoryLimitBytes
	t.Cleanup(func() {
		jsExecutionTimeout = originalTimeout
		jsMemoryLimitBytes = originalMemoryLimit
	})

	jsExecutionTimeout = 50 * time.Millisecond
	jsMemoryLimitBytes = 0

	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				while (true) {}
				function sendMessage() { return true; }
			`,
		},
	}
	defer sender.Destroy()

	err := sender.Init()
	if err == nil {
		t.Fatal("expected top-level infinite loop to be interrupted")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error for top-level loop, got %v", err)
	}
}

// TestJavaScriptSenderBoundsConcurrentAsyncOps verifies review-2026-11-30 P1-2:
// flooding concurrent timers + fetch calls hits the 32-slot cap instead of spawning unbounded goroutines.
func TestJavaScriptSenderBoundsConcurrentAsyncOps(t *testing.T) {
	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					for (let i = 0; i < 40; i++) {
						setTimeout(() => {}, 60000);
					}
					return fetch("https://example.com/blocked-by-cap").then(
						() => false,
						(err) => String(err).includes("too many concurrent async operations")
					);
				}
			`,
		},
	}
	defer sender.Destroy()

	if err := sender.SendTextMessage("hello", "title"); err != nil {
		t.Fatalf("expected async op cap to reject excess fetch cleanly, got %v", err)
	}
}

// review-2026-12-10: each JS invocation runs in a fresh Goja runtime (no cross-call
// state leakage), caps console output, clamps huge setTimeout delays, and limits
// outbound fetch/XHR body & header sizes.
func TestJavaScriptSenderFreshRuntimeIsolationAndResourceCaps(t *testing.T) {
	sender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					if (globalThis.__leakedCounter) {
						throw new Error("state leaked across invocations");
					}
					globalThis.__leakedCounter = 1;
					// Oversized console output should not panic or allocate unbounded logs.
					for (let i = 0; i < 200; i++) {
						console.log("x".repeat(512));
					}
					// Huge setTimeout delay should clamp instead of overflowing int64 duration.
					setTimeout(() => {}, 1e18);
					return true;
				}
			`,
		},
	}
	defer sender.Destroy()

	if err := sender.SendTextMessage("first", "t"); err != nil {
		t.Fatalf("first invocation failed: %v", err)
	}
	if err := sender.SendTextMessage("second", "t"); err != nil {
		t.Fatalf("second invocation failed (fresh runtime check): %v", err)
	}

	// Oversized fetch request body must be rejected before outbound network call.
	bigBodySender := &JavaScriptSender{
		Addition: Addition{
			Script: `
				function sendMessage() {
					const big = "a".repeat(2 * 1024 * 1024);
					return fetch("https://example.com/hook", { method: "POST", body: big }).then(
						() => false,
						(err) => String(err).includes("body exceeds")
					);
				}
			`,
		},
	}
	defer bigBodySender.Destroy()
	if err := bigBodySender.SendTextMessage("hi", "t"); err != nil {
		t.Fatalf("expected oversized fetch body to reject cleanly, got %v", err)
	}
}
