package javascript

import (
	"strings"
	"testing"
	"time"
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
