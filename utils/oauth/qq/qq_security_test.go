package qq

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestInitRequiresHTTPSAggregationURL(t *testing.T) {
	if err := (&QQ{Addition: Addition{AggregationURL: "http://login.example"}}).Init(); err == nil {
		t.Fatal("expected plaintext aggregation URL to be rejected")
	}
	provider := &QQ{Addition: Addition{AggregationURL: "https://login.example"}}
	if err := provider.Init(); err != nil {
		t.Fatalf("HTTPS aggregation URL rejected: %v", err)
	}
	provider.Destroy()
}

// TestQQCallbackScrubsAppKeyFromTransportErrors verifies review-2026-11-30 P1-5.
func TestQQCallbackScrubsAppKeyFromTransportErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secretAppKey = "super-secret-qq-appkey-999"
	provider := &QQ{
		Addition: Addition{
			AggregationURL: "https://127.0.0.1:1",
			AppId:          "qq-app-id-777",
			AppKey:         secretAppKey,
			LoginType:      "qq",
		},
	}
	if err := provider.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer provider.Destroy()

	const state = "test-qq-state"
	provider.stateCache.Set(state, true, 0)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=abc", nil)

	_, err := provider.OnCallback(ctx, state, map[string]string{"code": "abc"}, "https://panel.example/api/oauth_callback")
	if err == nil {
		t.Fatal("expected loopback QQ callback request to fail")
	}
	if strings.Contains(err.Error(), secretAppKey) {
		t.Fatalf("QQ transport error leaked AppKey: %v", err)
	}
}
