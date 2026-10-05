package jsonRpc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBuildContextMetaIgnoresQueryAuthorizationByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prev := allowLegacyJSONRPCQueryToken
	allowLegacyJSONRPCQueryToken = func() bool { return false }
	t.Cleanup(func() {
		allowLegacyJSONRPCQueryToken = prev
	})

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	req, _ := http.NewRequest(http.MethodGet, "/api/rpc2?Authorization=query-token", nil)
	c.Request = req

	meta := buildContextMeta(c, "guest")
	if meta.ClientToken != "" {
		t.Fatalf("expected query Authorization token to be ignored by default, got %q", meta.ClientToken)
	}
}

func TestBuildContextMetaAcceptsAuthorizationHeaderToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevAllow := allowLegacyJSONRPCQueryToken
	prevResolve := resolveClientUUIDByToken
	allowLegacyJSONRPCQueryToken = func() bool { return false }
	resolveClientUUIDByToken = func(token string) (string, error) {
		if token != "header-token" {
			t.Fatalf("unexpected token %q", token)
		}
		return "client-uuid-1", nil
	}
	t.Cleanup(func() {
		allowLegacyJSONRPCQueryToken = prevAllow
		resolveClientUUIDByToken = prevResolve
	})

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	req, _ := http.NewRequest(http.MethodGet, "/api/rpc2?Authorization=query-token", nil)
	req.Header.Set("Authorization", "Token header-token")
	c.Request = req

	meta := buildContextMeta(c, "client")
	if meta.ClientToken != "header-token" {
		t.Fatalf("expected Authorization header token to be used, got %q", meta.ClientToken)
	}
	if meta.ClientUUID != "client-uuid-1" {
		t.Fatalf("expected resolved client uuid, got %q", meta.ClientUUID)
	}
}

func TestBuildContextMetaAllowsQueryAuthorizationWhenCompatEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevAllow := allowLegacyJSONRPCQueryToken
	prevResolve := resolveClientUUIDByToken
	allowLegacyJSONRPCQueryToken = func() bool { return true }
	resolveClientUUIDByToken = func(token string) (string, error) {
		if token != "query-token" {
			t.Fatalf("unexpected token %q", token)
		}
		return "client-uuid-2", nil
	}
	t.Cleanup(func() {
		allowLegacyJSONRPCQueryToken = prevAllow
		resolveClientUUIDByToken = prevResolve
	})

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	req, _ := http.NewRequest(http.MethodGet, "/api/rpc2?Authorization=query-token", nil)
	c.Request = req

	meta := buildContextMeta(c, "client")
	if meta.ClientToken != "query-token" {
		t.Fatalf("expected query Authorization token when compat is enabled, got %q", meta.ClientToken)
	}
	if meta.ClientUUID != "client-uuid-2" {
		t.Fatalf("expected resolved client uuid, got %q", meta.ClientUUID)
	}
}
