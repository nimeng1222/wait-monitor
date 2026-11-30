package factory

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNewHTTPClientHasBoundedPoolAndRejectsHTTPSDowngrade(t *testing.T) {
	client := NewHTTPClient(time.Second)
	transport, ok := client.Transport.(*boundedTransport)
	if !ok || transport.MaxConnsPerHost <= 0 || transport.MaxIdleConnsPerHost <= 0 || transport.maxResponseBytes != MaxResponseBytes {
		t.Fatalf("OAuth transport is not bounded: %#v", client.Transport)
	}
	from, _ := url.Parse("https://provider.example/token")
	to, _ := url.Parse("http://provider.example/cleartext")
	if err := client.CheckRedirect(&http.Request{URL: to}, []*http.Request{{URL: from}}); err == nil {
		t.Fatal("expected HTTPS downgrade redirect to be rejected")
	}
	crossOrigin, _ := url.Parse("https://other.example/token")
	if err := client.CheckRedirect(&http.Request{URL: crossOrigin}, []*http.Request{{URL: from}}); err == nil {
		t.Fatal("expected cross-origin OAuth redirect to be rejected")
	}
}

func TestDecodeJSONResponseRejectsOversizedBody(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", MaxResponseBytes+1))),
	}
	var dst map[string]any
	if err := DecodeJSONResponse(resp, &dst); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}

// OAuth 出站默认必须拒绝私网/回环地址（review-2026-10-25 D4）：
// 出站拨号接 httpguard，管理员填的 Token/UserInfo URL 不能成为进内网的一跳。
func TestOAuthClientRejectsPrivateDialByDefault(t *testing.T) {
	t.Setenv(oauthAllowPrivateEndpointsEnv, "")
	client := NewHTTPClient(time.Second)
	transport := client.Transport.(*boundedTransport).Transport
	if transport.DialContext == nil {
		t.Fatal("OAuth transport has no guarded dialer")
	}
	// 回环地址：即使在测试环境也必须是"被守卫拒绝"而不是"连接成功/被拒连"。
	_, err := transport.DialContext(t.Context(), "tcp", "127.0.0.1:9")
	if err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("loopback dial should be refused by httpguard, got %v", err)
	}
}

// 显式开启后才允许私网端点（用于自建内网 IdP），并伴随启动告警。
func TestOAuthClientAllowsPrivateDialWhenExplicitlyEnabled(t *testing.T) {
	t.Setenv(oauthAllowPrivateEndpointsEnv, "true")
	if !AllowPrivateOAuthEndpoints() {
		t.Fatal("AllowPrivateOAuthEndpoints should report the explicit opt-in")
	}
	client := NewHTTPClient(time.Second)
	transport := client.Transport.(*boundedTransport).Transport
	// 拨一个必然拒绝连接的本地端口：错误应是"连接被拒"而非被守卫拦截。
	_, err := transport.DialContext(t.Context(), "tcp", "127.0.0.1:9")
	if err != nil && strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("explicit opt-in still blocked by httpguard: %v", err)
	}
}

// TestOAuthClientDisablesEnvProxy verifies review-2026-11-30 P2-2:
// transport.Proxy must be nil so HTTP_PROXY cannot bypass PublicOnlyDialContext.
func TestOAuthClientDisablesEnvProxy(t *testing.T) {
	client := NewHTTPClient(time.Second)
	transport := client.Transport.(*boundedTransport).Transport
	if transport.Proxy != nil {
		t.Fatal("OAuth transport must disable Proxy to prevent env proxy SSRF bypass")
	}
}
