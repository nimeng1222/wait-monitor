package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestLimitRequestBodyRejectsOversizedPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/limited", LimitRequestBody(8), func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		c.Status(http.StatusNoContent)
	})

	req, _ := http.NewRequest(http.MethodPost, "/limited", bytes.NewBufferString("0123456789"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected oversized request to fail with 413, got %d", w.Code)
	}
}

type readDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *readDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func TestRequestBodyGuardSetsAndClearsReadDeadline(t *testing.T) {
	oldSlots := requestBodySlots
	requestBodySlots = make(chan struct{}, 1)
	requestBodySlots <- struct{}{}
	defer func() { requestBodySlots = oldSlots }()

	w := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
	guard := newRequestBodyGuard(req, w, time.Second)
	if _, err := io.ReadAll(guard); err != nil {
		t.Fatalf("read guarded body: %v", err)
	}
	if len(w.deadlines) != 2 {
		t.Fatalf("expected set and clear deadlines, got %d calls", len(w.deadlines))
	}
	if w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
		t.Fatalf("unexpected deadlines: %#v", w.deadlines)
	}
	if len(requestBodySlots) != 0 {
		t.Fatal("request body slot was not released after EOF")
	}
}

func TestLimitRequestBodyRejectsWhenBodySlotsAreFull(t *testing.T) {
	oldSlots := requestBodySlots
	requestBodySlots = make(chan struct{}, 1)
	requestBodySlots <- struct{}{}
	defer func() { requestBodySlots = oldSlots }()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/limited", LimitRequestBody(8), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/limited", strings.NewReader("body"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected saturated body slots to return 429, got %d", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	<-requestBodySlots
}

func TestClientUUIDFromContextReturnsTrimmedValue(t *testing.T) {
	gin.SetMode(gin.TestMode)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("client_uuid", " client-123 ")

	if got := ClientUUIDFromContext(c); got != "client-123" {
		t.Fatalf("expected trimmed client uuid, got %q", got)
	}
}

// TestRespondErrorInternalLeaksNothingToClient 验证 review D1：err 详情不能进响应体，
// 客户端只能看到 publicMsg。响应体里的 message 必须等于传入的 publicMsg，
// 不含 err.Error() 的内容。
func TestRespondErrorInternalLeaksNothingToClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/something", nil)

	internalSecret := "internal-secret-path-/etc/passwd"
	RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", errDummy{msg: internalSecret})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", w.Code)
	}
	bodyStr := w.Body.String()
	if !strings.Contains(bodyStr, "Request failed") {
		t.Fatalf("expected response body to contain publicMsg, got %q", bodyStr)
	}
	if strings.Contains(bodyStr, internalSecret) {
		t.Fatalf("response body leaked internal err detail: %q", bodyStr)
	}
}

// TestRespondErrorInternalWithNilErrFallsBack 验证 err=nil 时退化为普通 RespondError，
// 不 panic、message 仍是 publicMsg。
func TestRespondErrorInternalWithNilErrFallsBack(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	RespondErrorInternal(c, http.StatusBadRequest, "bad input", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "bad input") {
		t.Fatalf("expected response body to contain publicMsg, got %q", w.Body.String())
	}
}

type errDummy struct{ msg string }

func (e errDummy) Error() string { return e.msg }

// TestTieredRequestBodyPoolsIsolatePublicFromAgentAndAdmin verifies review-2026-11-30 P1-4:
// saturating the public request-body pool (and its per-IP cap) must not block
// authenticated agent or admin request bodies.
func TestTieredRequestBodyPoolsIsolatePublicFromAgentAndAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origPublic := publicBodyPool
	origAgent := agentBodyPool
	origAdmin := adminBodyPool
	publicBodyPool = newRequestBodyPool(2, 1)
	agentBodyPool = newRequestBodyPool(2, 0)
	adminBodyPool = newRequestBodyPool(2, 0)
	t.Cleanup(func() {
		publicBodyPool = origPublic
		agentBodyPool = origAgent
		adminBodyPool = origAdmin
	})

	// Occupy IP A's per-IP public slot (1/1).
	releaseA, ok := publicBodyPool.acquire("198.51.100.1")
	if !ok {
		t.Fatal("failed to acquire first public slot for IP A")
	}
	defer releaseA()

	router := gin.New()
	router.POST("/public", LimitPublicRequestBody(1024), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.POST("/agent", LimitAgentRequestBody(1024), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.POST("/admin", LimitAdminRequestBody(1024), func(c *gin.Context) { c.Status(http.StatusNoContent) })

	// Same IP A hits per-IP cap (429).
	reqA := httptest.NewRequest(http.MethodPost, "/public", strings.NewReader("payload"))
	reqA.RemoteAddr = "198.51.100.1:1234"
	wA := httptest.NewRecorder()
	router.ServeHTTP(wA, reqA)
	if wA.Code != http.StatusTooManyRequests {
		t.Fatalf("expected same IP to hit public per-IP cap (429), got %d", wA.Code)
	}

	// Occupy remaining total public slot with IP B (2/2).
	releaseB, ok := publicBodyPool.acquire("198.51.100.2")
	if !ok {
		t.Fatal("failed to acquire second public slot for IP B")
	}
	defer releaseB()

	// IP C hits total public pool saturation (429).
	reqC := httptest.NewRequest(http.MethodPost, "/public", strings.NewReader("payload"))
	reqC.RemoteAddr = "198.51.100.3:1234"
	wC := httptest.NewRecorder()
	router.ServeHTTP(wC, reqC)
	if wC.Code != http.StatusTooManyRequests {
		t.Fatalf("expected saturated public pool to return 429, got %d", wC.Code)
	}

	// Agent and admin routes still succeed despite public pool exhaustion.
	reqAgent := httptest.NewRequest(http.MethodPost, "/agent", strings.NewReader("payload"))
	wAgent := httptest.NewRecorder()
	router.ServeHTTP(wAgent, reqAgent)
	if wAgent.Code != http.StatusNoContent {
		t.Fatalf("agent route blocked by public pool saturation: got %d", wAgent.Code)
	}

	reqAdmin := httptest.NewRequest(http.MethodPost, "/admin", strings.NewReader("payload"))
	wAdmin := httptest.NewRecorder()
	router.ServeHTTP(wAdmin, reqAdmin)
	if wAdmin.Code != http.StatusNoContent {
		t.Fatalf("admin route blocked by public pool saturation: got %d", wAdmin.Code)
	}
}
