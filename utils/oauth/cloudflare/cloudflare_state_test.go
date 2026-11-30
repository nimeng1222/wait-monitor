package cloudflare

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// review-2026-11-30 P1-5: Cloudflare Access provider must issue, verify, and
// consume server-side one-time state tokens matching GitHub/Generic.

func newTestCloudflare(t *testing.T) *Cloudflare {
	t.Helper()
	c := &Cloudflare{
		Addition: Addition{
			TeamDomain: "example-team",
			PolicyAUD:  "example-aud",
		},
	}
	if err := c.Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(func() { _ = c.Destroy() })
	return c
}

func TestCloudflareStateIssuedVerifiedAndConsumedOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c := newTestCloudflare(t)

	authURL, state := c.GetAuthorizationURL("https://panel.example/api/oauth_callback")
	if state == "" || len(state) < 32 {
		t.Fatalf("expected high-entropy state, got %q", state)
	}
	if !strings.Contains(authURL, "state="+state) {
		t.Fatalf("expected state in authURL, got %q", authURL)
	}

	// Unknown or empty state must be rejected before checking JWT header.
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/oauth_callback", nil)
	if _, err := c.OnCallback(ctx, "unknown-state", nil, ""); err == nil || !strings.Contains(err.Error(), "invalid state") {
		t.Fatalf("expected invalid state error, got %v", err)
	}

	// Valid state passes state check (fails on missing JWT), and is consumed so replay fails with invalid state.
	_, err := c.OnCallback(ctx, state, nil, "")
	if err == nil || strings.Contains(err.Error(), "invalid state") {
		t.Fatalf("expected valid state to advance to JWT check, got %v", err)
	}
	if _, err := c.OnCallback(ctx, state, nil, ""); err == nil || !strings.Contains(err.Error(), "invalid state") {
		t.Fatalf("expected replayed state to be rejected as invalid state, got %v", err)
	}
}

func TestCloudflareUninitializedStateCacheFailsClosed(t *testing.T) {
	c := &Cloudflare{}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/oauth_callback", nil)
	if _, err := c.OnCallback(ctx, "any", nil, ""); err == nil {
		t.Fatal("expected uninitialized Cloudflare provider to fail closed")
	}
}
