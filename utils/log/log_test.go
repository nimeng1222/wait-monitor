package log

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	wait_utils "github.com/wait/wait/utils"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestInfoIncludesGroupAndAttrs(t *testing.T) {
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(NewHandler(&output, slog.LevelDebug)))
	defer slog.SetDefault(original)

	Info("TEST", "hello world", slog.String("client_uuid", "client-1"))

	text := output.String()
	if !strings.Contains(text, "INFO/TEST") {
		t.Fatalf("expected group marker in log output, got %q", text)
	}
	if !strings.Contains(text, "hello world") {
		t.Fatalf("expected message in log output, got %q", text)
	}
	if !strings.Contains(text, "client_uuid") || !strings.Contains(text, "client-1") {
		t.Fatalf("expected attrs in log output, got %q", text)
	}
}

// review-2026-10-24 S03: use the real GORM parameter formatting path and raw
// SQL/error text, not a test that only checks ParamsFilter in isolation.
func TestGormLoggingNeverContainsSQLSecrets(t *testing.T) {
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(NewHandler(&output, slog.LevelDebug)))
	t.Cleanup(func() { slog.SetDefault(original) })
	logger := NewGormLogger().LogMode(gormlogger.Info)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if err := db.Exec("CREATE TABLE audit_secrets (auto_discovery_key text, two_factor text)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO audit_secrets VALUES (?, ?)", "synthetic-auto-key", "synthetic-totp-secret").Error; err != nil {
		t.Fatal(err)
	}
	trace := logger.(*GormLogger)
	trace.Trace(context.Background(), time.Now().Add(-time.Second), func() (string, int64) { return "SELECT 'synthetic-sql-literal'", 1 }, nil)
	trace.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT 'synthetic-error-sql'", 0 }, errors.New("driver echoed synthetic-driver-secret"))
	for _, secret := range []string{"synthetic-auto-key", "synthetic-totp-secret", "synthetic-sql-literal", "synthetic-error-sql", "synthetic-driver-secret"} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("SQL log contains %s", secret)
		}
	}
	if !strings.Contains(output.String(), "rows:1") || !strings.Contains(output.String(), "slow database query") || !strings.Contains(output.String(), "database query failed") {
		t.Fatal("safe timing/error diagnostics were lost")
	}
}

func TestGormTraceHonorsHandlerLevel(t *testing.T) {
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(NewHandler(&output, slog.LevelInfo)))
	t.Cleanup(func() { slog.SetDefault(original) })
	logger := NewGormLogger().LogMode(gormlogger.Info)
	logger.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT 1", 1 }, nil)
	if output.Len() != 0 {
		t.Fatal("debug trace bypassed the INFO handler")
	}
}

func TestHandlerSupportsWithAttrsAndWithGroup(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(NewHandler(&output, slog.LevelDebug)).WithGroup("RPC").With(
		slog.String("request_id", "req-1"),
		slog.String("client_uuid", "client-2"),
	)

	logger.Info("call completed")

	text := output.String()
	if !strings.Contains(text, "INFO/RPC") {
		t.Fatalf("expected grouped output, got %q", text)
	}
	if !strings.Contains(text, "request_id") || !strings.Contains(text, "req-1") {
		t.Fatalf("expected With attrs in output, got %q", text)
	}
	if !strings.Contains(text, "client_uuid") || !strings.Contains(text, "client-2") {
		t.Fatalf("expected With attrs in output, got %q", text)
	}
}

// TestLogHandlerDoesNotInterpretPercentFormatSpecifiers verifies review-2026-11-30 P3.
func TestLogHandlerDoesNotInterpretPercentFormatSpecifiers(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(NewHandler(&output, slog.LevelDebug))
	logger.Info("request failed", slog.String("path", "/api/%s%d%x"), slog.String("bad%key", "100%s"))

	text := output.String()
	if strings.Contains(text, "MISSING") {
		t.Fatalf("log handler interpreted format verbs in attrs: %q", text)
	}
	if !strings.Contains(text, "/api/%s%d%x") || !strings.Contains(text, "100%s") {
		t.Fatalf("literal percent strings were altered: %q", text)
	}
}

// review-2026-12-10: verify mutex-serialized writes across clones, non-TTY ANSI omission,
// WAIT_LOG_FORMAT=json structured output, and GORM release default Warn level.
func TestLogHandlerThreadSafetyNoANSIOnNonTTYAndJSONFormat(t *testing.T) {
	var output bytes.Buffer
	base := NewHandler(&output, slog.LevelDebug)
	loggerA := slog.New(base.WithGroup("A"))
	loggerB := slog.New(base.WithAttrs([]slog.Attr{slog.String("worker", "B")}))

	const goroutines = 16
	const perGoroutine = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if id%2 == 0 {
					loggerA.Info("event", slog.Int("g", id), slog.Int("i", i))
				} else {
					loggerB.Warn("event", slog.Int("g", id), slog.Int("i", i))
				}
			}
		}(g)
	}
	wg.Wait()

	text := output.String()
	if strings.Contains(text, "\033[") {
		t.Fatalf("expected non-TTY bytes.Buffer output to omit ANSI escapes, got %q", text[:min(len(text), 200)])
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != goroutines*perGoroutine {
		t.Fatalf("expected %d intact log lines, got %d", goroutines*perGoroutine, len(lines))
	}

	// WAIT_LOG_FORMAT=json produces valid JSON objects via slog.NewJSONHandler.
	t.Setenv("WAIT_LOG_FORMAT", "json")
	var jsonOut bytes.Buffer
	jsonLogger := slog.New(NewConfiguredHandler(&jsonOut, slog.LevelInfo))
	jsonLogger.Info("structured message", slog.String("component", "db"))

	var parsed map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("expected valid JSON log line, got %q: %v", jsonOut.String(), err)
	}
	if parsed["msg"] != "structured message" || parsed["component"] != "db" {
		t.Fatalf("unexpected JSON log payload: %#v", parsed)
	}
}

func TestNewGormLoggerDefaultsToWarnOnReleaseBuilds(t *testing.T) {
	origHash := wait_utils.VersionHash
	t.Cleanup(func() { wait_utils.VersionHash = origHash })

	wait_utils.VersionHash = "unknown"
	if lvl := NewGormLogger().LogLevel; lvl != gormlogger.Info {
		t.Fatalf("dev build GORM log level = %v, want Info", lvl)
	}

	wait_utils.VersionHash = "abc1234"
	if lvl := NewGormLogger().LogLevel; lvl != gormlogger.Warn {
		t.Fatalf("release build GORM log level = %v, want Warn", lvl)
	}
}
