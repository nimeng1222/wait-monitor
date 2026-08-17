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
