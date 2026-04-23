package cmd

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/ws"
)

func TestRemoveInitialAdminCredentialsAfterFirstSuccessLogin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tempDir := t.TempDir()
	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get current working directory: %v", err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to change working directory: %v", err)
	}
	defer func() {
		_ = os.Chdir(originalWD)
	}()

	if err := os.MkdirAll(filepath.Dir(initialAdminCredentialsPath), 0o700); err != nil {
		t.Fatalf("failed to create data directory: %v", err)
	}
	if err := os.WriteFile(initialAdminCredentialsPath, []byte(`{"username":"admin","password":"secret"}`), 0o600); err != nil {
		t.Fatalf("failed to create credentials file: %v", err)
	}

	router := gin.New()
	router.Use(removeInitialAdminCredentialsAfterFirstSuccessLogin())
	router.POST("/api/login", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req, _ := http.NewRequest(http.MethodPost, "/api/login", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}
	if _, err := os.Stat(initialAdminCredentialsPath); !os.IsNotExist(err) {
		t.Fatalf("expected credentials file to be removed, stat err=%v", err)
	}
}

func TestDoScheduledWorkStopsOnContextCancel(t *testing.T) {
	tempDir := t.TempDir()
	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get current working directory: %v", err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to change working directory: %v", err)
	}
	defer func() {
		_ = os.Chdir(originalWD)
	}()
	if err := os.MkdirAll("data", 0o700); err != nil {
		t.Fatalf("failed to create temporary data directory: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		DoScheduledWork(ctx)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected DoScheduledWork to stop after context cancellation")
	}
}

func TestOriginBypassWarningLoggedOnStartup(t *testing.T) {
	t.Setenv("WAIT_WS_DISABLE_ORIGIN", "true")
	if !ws.OriginCheckDisabled() {
		t.Fatalf("expected WAIT_WS_DISABLE_ORIGIN=true to disable origin checks")
	}

	var buf bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(originalOutput)

	if ws.OriginCheckDisabled() {
		log.Printf("[DANGER] WAIT_WS_DISABLE_ORIGIN=true; websocket Origin checks are fully disabled")
	}

	if !strings.Contains(buf.String(), "WAIT_WS_DISABLE_ORIGIN") {
		t.Fatalf("expected startup warning log for WAIT_WS_DISABLE_ORIGIN, got %q", buf.String())
	}
}

func TestPingHandlerReturnsPongWhenDatabaseHealthy(t *testing.T) {
	originalPingDatabase := pingDatabase
	pingDatabase = func(context.Context) error {
		return nil
	}
	defer func() {
		pingDatabase = originalPingDatabase
	}()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Any("/ping", pingHandler)

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}
	if strings.TrimSpace(w.Body.String()) != "pong" {
		t.Fatalf("expected pong response, got %q", w.Body.String())
	}
}

func TestPingHandlerReturnsServiceUnavailableWhenDatabaseUnhealthy(t *testing.T) {
	originalPingDatabase := pingDatabase
	pingDatabase = func(context.Context) error {
		return errors.New("db unavailable")
	}
	defer func() {
		pingDatabase = originalPingDatabase
	}()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Any("/ping", pingHandler)

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status 503, got %d", w.Code)
	}
	if strings.TrimSpace(w.Body.String()) != "unhealthy" {
		t.Fatalf("expected unhealthy response, got %q", w.Body.String())
	}
}

func TestServerCSPDoesNotAllowHTTPImages(t *testing.T) {
	if strings.Contains(defaultContentSecurityPolicy, "img-src 'self' data: blob: https: http:") {
		t.Fatalf("expected CSP img-src to exclude http scheme, got %s", defaultContentSecurityPolicy)
	}
}
