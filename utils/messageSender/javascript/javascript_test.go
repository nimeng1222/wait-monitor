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
