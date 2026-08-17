package httpguard

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestIsForbiddenIP(t *testing.T) {
	cases := []struct {
		name      string
		ip        string
		forbidden bool
	}{
		{"nil", "", true},
		{"unspecified v4", "0.0.0.0", true},
		{"unspecified v6", "::", true},
		{"loopback v4", "127.0.0.1", true},
		{"loopback v6", "::1", true},
		{"rfc1918 10/8", "10.0.0.5", true},
		{"rfc1918 172.16/12", "172.16.3.4", true},
		{"rfc1918 192.168/16", "192.168.1.1", true},
		{"link-local metadata", "169.254.169.254", true},
		{"link-local v6", "fe80::1", true},
		{"ula v6", "fd00:ec2::254", true},
		{"multicast", "224.0.0.1", true},
		{"ipv4-mapped loopback", "::ffff:127.0.0.1", true},
		{"ipv4-mapped private", "::ffff:192.168.1.1", true},
		{"public v4", "203.0.113.10", false},
		{"public v6", "2001:db8::1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ip net.IP
			if tc.ip != "" {
				ip = net.ParseIP(tc.ip)
				if ip == nil {
					t.Fatalf("test case ip %q failed to parse", tc.ip)
				}
			}
			if got := IsForbiddenIP(ip); got != tc.forbidden {
				t.Fatalf("IsForbiddenIP(%q) = %v, want %v", tc.ip, got, tc.forbidden)
			}
		})
	}
}

// TestPublicOnlyDialContextRejectsLoopback 验证 dial 路径本身拦截内网目标：
// 校验失败必须发生在真正建立连接之前（SSRF 闭合点）。
func TestPublicOnlyDialContextRejectsLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := PublicOnlyDialContext(ctx, "tcp", "127.0.0.1:80")
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected loopback dial to be rejected")
	}
	if conn != nil {
		t.Fatal("rejected dial must not return a connection")
	}
}

// TestPublicOnlyDialContextRejectsUnspecified 验证 0.0.0.0 同样被拒绝。
func TestPublicOnlyDialContextRejectsUnspecified(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := PublicOnlyDialContext(ctx, "tcp", "0.0.0.0:80"); err == nil {
		t.Fatal("expected unspecified address dial to be rejected")
	}
}

func TestNewSafeClientRejectsHTTPSDowngradeRedirect(t *testing.T) {
	client := NewSafeClient(time.Second)
	from, _ := url.Parse("https://relay.example/start")
	to, _ := url.Parse("http://relay.example/cleartext")
	req := &http.Request{URL: to}
	via := []*http.Request{{URL: from}}
	if err := client.CheckRedirect(req, via); err == nil {
		t.Fatal("expected HTTPS to HTTP redirect to be rejected")
	}
}
