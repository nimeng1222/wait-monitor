package utils

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGetSchemeTrustsLoopbackProxyHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "")
	t.Setenv("WAIT_TRUSTED_PROXIES", "")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https, http")
	c.Request = req

	if scheme := GetScheme(c); scheme != "https" {
		t.Fatalf("expected trusted loopback proxy header to set https, got %q", scheme)
	}
}

func TestGetSchemeIgnoresForwardedHeadersFromPublicEmptyAndRFC1918PeersByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "")
	t.Setenv("WAIT_TRUSTED_PROXIES", "")

	for _, remoteAddr := range []string{
		"",
		"203.0.113.10:4321",
		"10.0.0.5:4321",
		"172.16.1.2:4321",
		"192.168.1.50:4321",
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req, _ := http.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-Proto", "https")
		c.Request = req

		if scheme := GetScheme(c); scheme != "http" {
			t.Fatalf("remoteAddr=%q: expected untrusted peer to stay http, got %q", remoteAddr, scheme)
		}
	}
}

// review-2026-12-10: verify unified proxy trust rules across WAIT_TRUSTED_PROXIES,
// WAIT_TRUST_PROXY_HEADERS, empty remoteAddr fail-closed, and ParseForwardedProto.
func TestTrustedProxiesAndIsTrustedProxyPeer(t *testing.T) {
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "")
	t.Setenv("WAIT_TRUSTED_PROXIES", "10.10.0.0/24, invalid-cidr, 192.168.5.10, , 2001:db8::/32")

	got := TrustedProxiesFromEnv()
	want := []string{"10.10.0.0/24", "192.168.5.10", "2001:db8::/32"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TrustedProxiesFromEnv() = %v, want %v", got, want)
	}

	if !IsTrustedProxyPeer("10.10.0.42:8080") {
		t.Fatal("expected peer inside configured CIDR to be trusted")
	}
	if !IsTrustedProxyPeer("192.168.5.10:9000") {
		t.Fatal("expected exact configured IP peer to be trusted")
	}
	if !IsTrustedProxyPeer("[2001:db8::1]:443") {
		t.Fatal("expected IPv6 peer inside configured CIDR to be trusted")
	}
	if IsTrustedProxyPeer("127.0.0.1:1234") {
		t.Fatal("expected loopback NOT to be implicitly trusted when WAIT_TRUSTED_PROXIES is explicitly set")
	}
	if IsTrustedProxyPeer("10.10.1.1:8080") {
		t.Fatal("expected peer outside configured CIDR to be rejected")
	}
	if IsTrustedProxyPeer("") {
		t.Fatal("expected empty remoteAddr to fail closed")
	}

	// WAIT_TRUST_PROXY_HEADERS=true trusts non-empty peers, still fails closed on empty remoteAddr.
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "true")
	if !IsTrustedProxyPeer("198.51.100.2:1234") {
		t.Fatal("expected WAIT_TRUST_PROXY_HEADERS=true to trust non-empty peer")
	}
	if IsTrustedProxyPeer("") {
		t.Fatal("expected empty remoteAddr to fail closed even when WAIT_TRUST_PROXY_HEADERS=true")
	}
}

func TestParseForwardedProto(t *testing.T) {
	cases := map[string]string{
		"https":             "https",
		"HTTPS":             "https",
		"http":              "http",
		"https, http":       "https",
		" http , https ":    "http",
		"javascript, https": "",
		"":                  "",
	}
	for in, want := range cases {
		if got := ParseForwardedProto(in); got != want {
			t.Fatalf("ParseForwardedProto(%q) = %q, want %q", in, got, want)
		}
	}
}

// review-2026-12-10: verify GetCallbackURL prefers WAIT_PUBLIC_URL and validates c.Request.Host.
func TestGetCallbackURLPrefersPublicURLAndValidatesHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("WAIT_TRUST_PROXY_HEADERS", "")
	t.Setenv("WAIT_TRUSTED_PROXIES", "")

	// WAIT_PUBLIC_URL takes precedence.
	t.Setenv("WAIT_PUBLIC_URL", "https://monitor.example.com/")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Host = "evil.example.com"
	req.RemoteAddr = "203.0.113.5:1234"
	c.Request = req
	if got := GetCallbackURL(c); got != "https://monitor.example.com/api/oauth_callback" {
		t.Fatalf("GetCallbackURL with WAIT_PUBLIC_URL = %q", got)
	}

	// Unset WAIT_PUBLIC_URL -> validates c.Request.Host.
	t.Setenv("WAIT_PUBLIC_URL", "")
	req.Host = "panel.example.com:8443"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := GetCallbackURL(c); got != "https://panel.example.com:8443/api/oauth_callback" {
		t.Fatalf("GetCallbackURL valid host = %q", got)
	}

	// Invalid Host headers must return empty string (fail closed).
	for _, badHost := range []string{
		"",
		"evil.com/path",
		"evil.com\\path",
		"good.com@evil.com",
		"evil.com?x=1",
		"evil.com#frag",
		"evil.com\r\nX-Injected: 1",
		"evil com",
		"panel.example.com:notaport",
	} {
		req.Host = badHost
		if got := GetCallbackURL(c); got != "" {
			t.Fatalf("expected invalid host %q to return empty callback URL, got %q", badHost, got)
		}
	}
}
