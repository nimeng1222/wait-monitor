// Package httpguard 提供带 SSRF 防护的出站 HTTP 工具：拒绝解析到内网/环回/链路本地/
// 组播地址的目标，并在连接时按已校验 IP 直接拨号，消除"校验用一次 DNS、连接用另一次 DNS"
// 的 rebinding 窗口。抽成公共包供 webhook / javascript sender 等多处复用（review-fix S-M7/S-M8）。
package httpguard

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Keep the special-purpose policy aligned with the Agent's ping policy.
// IsPrivate alone does not cover shared-address metadata services or IPv6
// address translation ranges. review-2026-10-24 S04
var forbiddenPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),       // review-2026-12-10: deprecated IPv6 site-local
	netip.MustParsePrefix("::ffff:0:0:0/96"), // review-2026-12-10: RFC 2765 IPv4-translated
	netip.MustParsePrefix("ff00::/8"),
}

// IsForbiddenIP rejects non-public targets, including IPv4-mapped IPv6.
func IsForbiddenIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	for _, prefix := range forbiddenPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

func resolvePublicHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if IsForbiddenIP(ip) {
			return nil, fmt.Errorf("requests to private/internal addresses are not allowed")
		}
		return []net.IP{ip}, nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("host resolved to no addresses")
	}
	for _, ip := range ips {
		if IsForbiddenIP(ip) {
			return nil, fmt.Errorf("requests to private/internal addresses are not allowed")
		}
	}
	return ips, nil
}

// NewDialContext returns a DialContext function with optional SSRF IP filtering
// and configurable dial timeout, shared by HTTP, SMTP, and webhook transports.
// When allowPrivate is false, the target is resolved and every IP is checked
// against IsForbiddenIP before dialing the verified IP directly (no DNS rebinding).
// review-2026-12-10
func NewDialContext(allowPrivate bool, timeout time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: timeout}
		if allowPrivate {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := resolvePublicHost(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("failed to connect to %s", address)
	}
}

var defaultPublicOnlyDial = NewDialContext(false, 30*time.Second)

// PublicOnlyDialContext 在建立连接前解析并校验目标 IP，拒绝内网地址，
// 再按已校验 IP 拨号，消除 DNS-rebinding 窗口。
func PublicOnlyDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return defaultPublicOnlyDial(ctx, network, address)
}

// NewSafeClient 返回一个禁止访问内网地址、并对重定向再次校验协议的 HTTP client。
func NewSafeClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           PublicOnlyDialContext,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to non-http(s) scheme is not allowed")
			}
			// A relay checked as HTTPS must never hand the credential to a
			// plaintext hop. HTTP remains available only when it was the
			// explicitly configured initial scheme.
			if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("redirect from https to http is not allowed")
			}
			return nil
		},
	}
}

// NewCredentialClient keeps notification credentials on their configured
// origin, including custom authentication headers which net/http does not
// strip on redirects. Public monitoring may still follow safe cross-origin
// redirects through NewSafeClient. review-2026-10-24 S05
func NewCredentialClient(timeout time.Duration) *http.Client {
	client := NewSafeClient(timeout)
	check := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := check(req, via); err != nil {
			return err
		}
		if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
			return fmt.Errorf("cross-origin credential redirect is not allowed")
		}
		return nil
	}
	return client
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return a.User == nil && b.User == nil && strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}
