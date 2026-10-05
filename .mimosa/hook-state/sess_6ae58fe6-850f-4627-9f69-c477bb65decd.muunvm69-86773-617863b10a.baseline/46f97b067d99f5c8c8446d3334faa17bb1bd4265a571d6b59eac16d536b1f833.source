package utils

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGetSchemeTrustsPrivateProxyHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalTrust := trustForwardedSchemeHeaders
	defer func() {
		trustForwardedSchemeHeaders = originalTrust
	}()
	trustForwardedSchemeHeaders = func() bool { return false }

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	c.Request = req

	if scheme := GetScheme(c); scheme != "https" {
		t.Fatalf("expected trusted proxy header to set https, got %q", scheme)
	}
}

func TestGetSchemeIgnoresForwardedHeadersFromPublicPeers(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalTrust := trustForwardedSchemeHeaders
	defer func() {
		trustForwardedSchemeHeaders = originalTrust
	}()
	trustForwardedSchemeHeaders = func() bool { return false }

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.10:4321"
	req.Header.Set("X-Forwarded-Proto", "https")
	c.Request = req

	if scheme := GetScheme(c); scheme != "http" {
		t.Fatalf("expected untrusted peer to be ignored, got %q", scheme)
	}
}
