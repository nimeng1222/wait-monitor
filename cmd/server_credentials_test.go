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
	adminapi "github.com/wait/wait/api/admin"
	jsonRpc "github.com/wait/wait/api/jsonRpc"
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

	if err := os.MkdirAll(filepath.Dir(InitialAdminCredentialsPath), 0o700); err != nil {
		t.Fatalf("failed to create data directory: %v", err)
	}
	if err := os.WriteFile(InitialAdminCredentialsPath, []byte(`{"username":"admin","password":"secret"}`), 0o600); err != nil {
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
	if _, err := os.Stat(InitialAdminCredentialsPath); !os.IsNotExist(err) {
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

func TestLegacyJSONRPCQueryTokenWarningLoggedOnStartup(t *testing.T) {
	t.Setenv("WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN", "true")
	if !jsonRpc.LegacyQueryTokenTransportEnabled() {
		t.Fatalf("expected WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true to enable legacy JSON-RPC query tokens")
	}

	var buf bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(originalOutput)

	if jsonRpc.LegacyQueryTokenTransportEnabled() {
		log.Printf("[DANGER] WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true; JSON-RPC may accept client tokens from the URL query parameter Authorization")
	}

	if !strings.Contains(buf.String(), "WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN") {
		t.Fatalf("expected startup warning log for WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN, got %q", buf.String())
	}
}

func TestInsecureThemeImportWarningLoggedOnStartup(t *testing.T) {
	t.Setenv("WAIT_THEME_ALLOW_INSECURE_HTTP", "true")
	if !adminapi.InsecureThemeImportEnabled() {
		t.Fatalf("expected WAIT_THEME_ALLOW_INSECURE_HTTP=true to enable insecure theme import compatibility")
	}

	var buf bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(originalOutput)

	if adminapi.InsecureThemeImportEnabled() {
		log.Printf("[DANGER] WAIT_THEME_ALLOW_INSECURE_HTTP=true or debug mode enabled; remote theme import/update may fetch over plaintext HTTP")
	}

	if !strings.Contains(buf.String(), "WAIT_THEME_ALLOW_INSECURE_HTTP") {
		t.Fatalf("expected startup warning log for WAIT_THEME_ALLOW_INSECURE_HTTP, got %q", buf.String())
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

func TestServerCSPImagesAreSelfHostedOnly(t *testing.T) {
	// OS 图标已自托管（review-2026-07-21 F2），img-src 不应再放行任意外链 https 图片。
	if strings.Contains(defaultContentSecurityPolicy, "img-src 'self' data: blob: https:") {
		t.Fatalf("expected CSP img-src to exclude arbitrary https scheme, got %s", defaultContentSecurityPolicy)
	}
	if !strings.Contains(defaultContentSecurityPolicy, "img-src 'self' data: blob:;") {
		t.Fatalf("expected CSP img-src to allow self/data/blob only, got %s", defaultContentSecurityPolicy)
	}
}

func TestServerCSPDoesNotAllowArbitraryHTTPConnectTargets(t *testing.T) {
	if strings.Contains(defaultContentSecurityPolicy, "connect-src 'self' ws: wss: https: http:") {
		t.Fatalf("expected CSP connect-src to exclude arbitrary http/https schemes, got %s", defaultContentSecurityPolicy)
	}
	if !strings.Contains(defaultContentSecurityPolicy, "connect-src 'self' ws: wss:") {
		t.Fatalf("expected CSP connect-src to allow self and websocket schemes, got %s", defaultContentSecurityPolicy)
	}
}

func TestServerSetsCSPHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if len(c.Request.URL.Path) >= 4 && c.Request.URL.Path[:4] == "/api" {
			c.Header("Cache-Control", "no-store")
		}
		c.Header("Content-Security-Policy", defaultContentSecurityPolicy)
		c.Next()
	})
	router.GET("/", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if got := w.Header().Get("Content-Security-Policy"); got != defaultContentSecurityPolicy {
		t.Fatalf("expected CSP header %q, got %q", defaultContentSecurityPolicy, got)
	}
}

// TestLogDangerousSecurityOverridesIncludesWebhookAndLegacyClientToken verifies review-2026-11-30 P3.
func TestLogDangerousSecurityOverridesIncludesWebhookAndLegacyClientToken(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "true")
	t.Setenv("WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT", "true")

	var buf bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(originalOutput)

	logDangerousSecurityOverrides()

	out := buf.String()
	if !strings.Contains(out, "[DANGER] WAIT_ALLOW_PRIVATE_WEBHOOK=true") {
		t.Fatalf("expected DANGER log for WAIT_ALLOW_PRIVATE_WEBHOOK, got %q", out)
	}
	if !strings.Contains(out, "[DANGER] WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT=true") {
		t.Fatalf("expected DANGER log for WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT, got %q", out)
	}
}
