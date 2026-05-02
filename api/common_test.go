package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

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

func TestClientUUIDFromContextReturnsTrimmedValue(t *testing.T) {
	gin.SetMode(gin.TestMode)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("client_uuid", " client-123 ")

	if got := ClientUUIDFromContext(c); got != "client-123" {
		t.Fatalf("expected trimmed client uuid, got %q", got)
	}
}
