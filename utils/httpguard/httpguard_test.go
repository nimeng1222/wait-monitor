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
		{"shared metadata", "100.100.100.200", true},
		{"shared lower boundary", "100.64.0.0", true},
		{"shared upper boundary", "100.127.255.255", true},
		{"mapped shared metadata", "::ffff:100.100.100.200", true},
		{"reserved IPv4", "240.0.0.1", true},
		{"benchmarking", "198.18.0.1", true},
		{"documentation IPv4", "203.0.113.10", true},
		{"documentation IPv6", "2001:db8::1", true},
		{"NAT64 metadata", "64:ff9b::a9fe:a9fe", true},
		{"6to4 private", "2002:a00:1::1", true},
		{"deprecated site-local v6", "fec0::1", true},
		{"ipv4-translated v6", "::ffff:0:192.168.1.1", true},
		{"ipv4-translated v6 public", "::ffff:0:8.8.8.8", true},
		{"public v4", "8.8.8.8", false},
		{"public v6", "2606:4700:4700::1111", false},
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

// review-2026-10-24 S04: the real dial gate must reject these targets before
// any socket is opened; a cancelled context must not be the rejection reason.
func TestPublicOnlyDialRejectsSpecialPurposeAddresses(t *testing.T) {
	for _, host := range []string{"100.100.100.200", "::ffff:100.100.100.200", "198.18.0.1", "64:ff9b::a9fe:a9fe"} {
		conn, err := PublicOnlyDialContext(context.Background(), "tcp", net.JoinHostPort(host, "80"))
		if conn != nil {
			conn.Close()
			t.Fatal("forbidden target returned a connection")
		}
		if err == nil || err.Error() != "requests to private/internal addresses are not allowed" {
			t.Fatalf("target %s was not rejected by the address gate: %v", host, err)
		}
	}
}

func TestCredentialClientRedirectPolicy(t *testing.T) {
	client := NewCredentialClient(time.Second)
	from, _ := http.NewRequest("GET", "https://notify.example/start", nil)
	from.Header.Set("X-API-Key", "synthetic-secret")
	for _, tc := range []struct {
		target  string
		allowed bool
	}{
		{"https://notify.example/next", true},
		{"https://NOTIFY.example:443/next", true},
		{"http://notify.example/next", false},
		{"https://other.example/next", false},
		{"https://notify.example:8443/next", false},
		{"https://sub.notify.example/next", false},
		{"https://user:password@notify.example/next", false},
	} {
		next, _ := http.NewRequest("GET", tc.target, nil)
		if err := client.CheckRedirect(next, []*http.Request{from}); (err == nil) != tc.allowed {
			t.Errorf("redirect to %s: allowed=%t, err=%v", tc.target, tc.allowed, err)
		}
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

// review-2026-12-10: verify NewSafeClient sets transport timeouts and NewDialContext
// supports both public-only SSRF enforcement and allowPrivate opt-in.
func TestNewSafeClientTransportTimeoutsAndNewDialContext(t *testing.T) {
	client := NewSafeClient(20 * time.Second)
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", client.Transport)
	}
	if tr.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 10s", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 15*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 15s", tr.ResponseHeaderTimeout)
	}
	if tr.ExpectContinueTimeout != 1*time.Second {
		t.Fatalf("ExpectContinueTimeout = %v, want 1s", tr.ExpectContinueTimeout)
	}

	// Start a loopback TCP listener to verify allowPrivate=false rejects and allowPrivate=true connects.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	publicDial := NewDialContext(false, 2*time.Second)
	if conn, err := publicDial(context.Background(), "tcp", ln.Addr().String()); err == nil {
		_ = conn.Close()
		t.Fatal("expected NewDialContext(false) to reject loopback listener")
	}

	privateDial := NewDialContext(true, 2*time.Second)
	conn, err := privateDial(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("expected NewDialContext(true) to reach loopback listener, got %v", err)
	}
	_ = conn.Close()
}
