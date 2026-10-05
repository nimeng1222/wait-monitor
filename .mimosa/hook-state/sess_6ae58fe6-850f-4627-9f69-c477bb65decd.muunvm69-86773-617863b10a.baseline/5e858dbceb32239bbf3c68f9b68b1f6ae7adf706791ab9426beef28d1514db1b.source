package log

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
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
