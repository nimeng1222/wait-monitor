package terminal

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func TestBindTerminalAgentRequiresActiveSession(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	if session, err := BindTerminalAgent("missing", "client-1", &websocket.Conn{}); !errors.Is(err, ErrTerminalSessionNotFound) || session != nil {
		t.Fatalf("expected missing session bind to fail with not found error")
	}
}

func TestBindTerminalAgentStoresConnection(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	session := &TerminalSession{UUID: "client-1"}
	conn := &websocket.Conn{}
	StoreTerminalSession("session-1", session)

	bound, err := BindTerminalAgent("session-1", "client-1", conn)
	if err != nil {
		t.Fatalf("expected bind to succeed")
	}
	if bound != session {
		t.Fatalf("expected returned session pointer to match stored session")
	}
	if session.AgentConn() != conn {
		t.Fatalf("expected agent connection to be stored on session")
	}
}

func TestBindTerminalAgentRejectsMismatchedClient(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	session := &TerminalSession{UUID: "client-1"}
	StoreTerminalSession("session-1", session)

	if bound, err := BindTerminalAgent("session-1", "client-2", &websocket.Conn{}); !errors.Is(err, ErrTerminalAgentMismatch) || bound != nil {
		t.Fatalf("expected mismatched client bind to be rejected")
	}
	if session.AgentConn() != nil {
		t.Fatalf("expected mismatched bind to leave agent unset")
	}
}

func TestBindTerminalAgentRejectsSecondBind(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	session := &TerminalSession{UUID: "client-1"}
	firstConn := &websocket.Conn{}
	secondConn := &websocket.Conn{}
	StoreTerminalSession("session-1", session)

	if _, err := BindTerminalAgent("session-1", "client-1", firstConn); err != nil {
		t.Fatalf("expected first bind to succeed: %v", err)
	}
	if bound, err := BindTerminalAgent("session-1", "client-1", secondConn); !errors.Is(err, ErrTerminalAgentAlreadyBound) || bound != nil {
		t.Fatalf("expected second bind to be rejected")
	}
	if session.AgentConn() != firstConn {
		t.Fatalf("expected original agent connection to be preserved")
	}
}

func TestReportTerminalForwardErrorDoesNotBlockOnSecondSend(t *testing.T) {
	errChan := make(chan error, 1)
	reportTerminalForwardError(errChan, errors.New("first"))

	done := make(chan struct{})
	go func() {
		reportTerminalForwardError(errChan, errors.New("second"))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected second error report to be non-blocking")
	}

	select {
	case err := <-errChan:
		if err == nil || err.Error() != "first" {
			t.Fatalf("expected first error to be preserved, got %v", err)
		}
	default:
		t.Fatal("expected first error to remain available")
	}
}

func TestBuildTerminalAuditMessagesIncludeClientUUID(t *testing.T) {
	requestMessage := buildTerminalRequestAuditMessage("session-1", "client-1")
	if !strings.Contains(requestMessage, "id=session-1") || !strings.Contains(requestMessage, "client=client-1") {
		t.Fatalf("unexpected terminal request audit message: %q", requestMessage)
	}

	rejectedMessage := buildTerminalRejectedAuditMessage("client-1", "session_limit_reached")
	if !strings.Contains(rejectedMessage, "client=client-1") || !strings.Contains(rejectedMessage, "reason=session_limit_reached") {
		t.Fatalf("unexpected terminal rejected audit message: %q", rejectedMessage)
	}

	establishedMessage := buildTerminalEstablishedAuditMessage("session-1", "client-1")
	if !strings.Contains(establishedMessage, "terminal id:session-1") || !strings.Contains(establishedMessage, "client=client-1") {
		t.Fatalf("unexpected terminal established audit message: %q", establishedMessage)
	}

	stats := TerminalSessionStats{
		EstablishedAt:     time.Date(2026, 4, 24, 22, 0, 0, 0, time.UTC),
		LastActivityAt:    time.Date(2026, 4, 24, 22, 4, 0, 0, time.UTC),
		BrowserInputBytes: 12,
		AgentOutputBytes:  34,
	}
	disconnectedMessage := buildTerminalDisconnectedAuditMessage("session-1", "client-1", 5*time.Second, stats, "idle_timeout")
	if !strings.Contains(disconnectedMessage, "terminal id:session-1") || !strings.Contains(disconnectedMessage, "client=client-1") || !strings.Contains(disconnectedMessage, "duration:5s") || !strings.Contains(disconnectedMessage, "browser_input_bytes=12") || !strings.Contains(disconnectedMessage, "agent_output_bytes=34") || !strings.Contains(disconnectedMessage, "reason=idle_timeout") {
		t.Fatalf("unexpected terminal disconnected audit message: %q", disconnectedMessage)
	}
}

func TestCreateTerminalSessionRejectsSecondSessionForSameClient(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	if err := CreateTerminalSession("session-1", &TerminalSession{UUID: "client-1"}); err != nil {
		t.Fatalf("expected first session create to succeed: %v", err)
	}
	if err := CreateTerminalSession("session-2", &TerminalSession{UUID: "client-1"}); !errors.Is(err, ErrTerminalClientSessionLimit) {
		t.Fatalf("expected duplicate client session to be rejected, got %v", err)
	}
}

func TestCreateTerminalSessionRejectsPerUserLimit(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	for i := 0; i < terminalMaxSessionsPerUser; i++ {
		if err := CreateTerminalSession(fmt.Sprintf("session-%d", i), &TerminalSession{UUID: fmt.Sprintf("client-%d", i), UserUUID: "admin-1"}); err != nil {
			t.Fatalf("expected session %d create to succeed: %v", i, err)
		}
	}
	if err := CreateTerminalSession("session-overflow", &TerminalSession{UUID: "client-overflow", UserUUID: "admin-1"}); !errors.Is(err, ErrTerminalUserSessionLimit) {
		t.Fatalf("expected per-user session limit error, got %v", err)
	}
}

func TestCreateTerminalSessionRejectsGlobalLimit(t *testing.T) {
	TerminalSessions = make(map[string]*TerminalSession)

	for i := 0; i < terminalMaxSessionsGlobal; i++ {
		if err := CreateTerminalSession(fmt.Sprintf("session-%d", i), &TerminalSession{UUID: fmt.Sprintf("client-%d", i), UserUUID: fmt.Sprintf("admin-%d", i)}); err != nil {
			t.Fatalf("expected session %d create to succeed: %v", i, err)
		}
	}
	if err := CreateTerminalSession("session-overflow", &TerminalSession{UUID: "client-overflow", UserUUID: "admin-overflow"}); !errors.Is(err, ErrTerminalGlobalSessionLimit) {
		t.Fatalf("expected global session limit error, got %v", err)
	}
}

func TestTerminalSessionRecordsActivityStats(t *testing.T) {
	session := &TerminalSession{}
	browserAt := time.Date(2026, 4, 24, 22, 1, 0, 0, time.UTC)
	agentAt := browserAt.Add(2 * time.Second)

	session.RecordBrowserActivity(10, browserAt)
	session.RecordAgentActivity(20, agentAt)

	stats := session.SnapshotStats()
	if stats.BrowserInputBytes != 10 || stats.AgentOutputBytes != 20 {
		t.Fatalf("unexpected terminal activity counters: %#v", stats)
	}
	if !stats.LastActivityAt.Equal(agentAt) {
		t.Fatalf("expected last activity to track latest message time, got %v", stats.LastActivityAt)
	}
}

func TestRequestTerminalReturnsUnauthorizedWhenRequesterUUIDMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := terminalAccessAllowed
	defer func() {
		terminalAccessAllowed = originalAllowed
	}()

	terminalAccessAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.GET("/terminal/:uuid", RequestTerminal)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/client-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 response when requester uuid missing, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequestTerminalReturnsForbiddenWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := terminalAccessAllowed
	defer func() {
		terminalAccessAllowed = originalAllowed
	}()

	terminalAccessAllowed = func() (bool, error) { return false, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.GET("/terminal/:uuid", RequestTerminal)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/client-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 response when terminal access is disabled, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequestTerminalUsesAllowlistWhenCORSEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := terminalAccessAllowed
	originalGetAllowCors := getAllowCors
	defer func() {
		terminalAccessAllowed = originalAllowed
		getAllowCors = originalGetAllowCors
	}()

	terminalAccessAllowed = func() (bool, error) { return true, nil }

	t.Setenv("WAIT_CORS_ALLOWLIST", "https://panel.example.com")

	getAllowCors = func() bool { return true }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.GET("/terminal/:uuid", RequestTerminal)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/client-1", nil)
	req.Header.Set("Origin", "https://panel.example.com")
	req.Host = "wait.local"
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code == http.StatusForbidden {
		t.Fatalf("expected allowlisted cross-origin terminal request to not be forbidden, got %d", w.Code)
	}
}

func TestRequestTerminalRejectsUnlistedCrossOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := terminalAccessAllowed
	originalGetAllowCors := getAllowCors
	defer func() {
		terminalAccessAllowed = originalAllowed
		getAllowCors = originalGetAllowCors
	}()

	terminalAccessAllowed = func() (bool, error) { return true, nil }

	t.Setenv("WAIT_CORS_ALLOWLIST", "https://panel.example.com")

	getAllowCors = func() bool { return true }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.GET("/terminal/:uuid", RequestTerminal)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/client-1", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	req.Host = "wait.local"
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code == http.StatusSwitchingProtocols {
		t.Fatalf("expected unlisted cross-origin terminal request to be rejected, got 101")
	}
}

func TestEstablishConnectionReturnsUnauthorizedWhenClientUUIDMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.GET("/api/clients/terminal", EstablishConnection)

	req, _ := http.NewRequest(http.MethodGet, "/api/clients/terminal?id=session-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when client_uuid is missing, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEstablishConnectionReturnsNotFoundWhenSessionMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	TerminalSessions = make(map[string]*TerminalSession)

	originalAllowed := terminalAccessAllowed
	defer func() {
		terminalAccessAllowed = originalAllowed
	}()
	terminalAccessAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", "client")
		c.Set("client_uuid", "client-1")
		c.Next()
	})
	router.GET("/terminal/establish", EstablishConnection)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/establish?id=missing", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when session is missing, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEstablishConnectionReturnsForbiddenForMismatchedClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	TerminalSessions = make(map[string]*TerminalSession)
	StoreTerminalSession("session-1", &TerminalSession{UUID: "client-2", Browser: &websocket.Conn{}})

	originalAllowed := terminalAccessAllowed
	defer func() {
		terminalAccessAllowed = originalAllowed
	}()
	terminalAccessAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", "client")
		c.Set("client_uuid", "client-1")
		c.Next()
	})
	router.GET("/terminal/establish", EstablishConnection)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/establish?id=session-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched client, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEstablishConnectionReturnsConflictWhenAgentAlreadyBound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	TerminalSessions = make(map[string]*TerminalSession)
	StoreTerminalSession("session-1", &TerminalSession{UUID: "client-1", Browser: &websocket.Conn{}, Agent: &websocket.Conn{}})

	originalAllowed := terminalAccessAllowed
	defer func() {
		terminalAccessAllowed = originalAllowed
	}()
	terminalAccessAllowed = func() (bool, error) { return true, nil }

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", "client")
		c.Set("client_uuid", "client-1")
		c.Next()
	})
	router.GET("/terminal/establish", EstablishConnection)

	req, _ := http.NewRequest(http.MethodGet, "/terminal/establish?id=session-1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 when agent already bound, got %d: %s", w.Code, w.Body.String())
	}
}
