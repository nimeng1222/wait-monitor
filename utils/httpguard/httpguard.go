// Package httpguard 提供带 SSRF 防护的出站 HTTP 工具：拒绝解析到内网/环回/链路本地/
// 组播地址的目标，并在连接时按已校验 IP 直接拨号，消除"校验用一次 DNS、连接用另一次 DNS"
// 的 rebinding 窗口。抽成公共包供 webhook / javascript sender 等多处复用（review-fix S-M7/S-M8）。
package httpguard

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// IsForbiddenIP 判定一个 IP 是否禁止对外请求命中（SSRF 防护）。
// 环回 / 私网 / 链路本地（含 169.254.169.254 元数据）/ 未指定 / 组播 均视为内网地址；
// IPv6 元数据 fd00:ec2::254 属唯一本地地址，被 IsPrivate 覆盖。
func IsForbiddenIP(ip net.IP) bool {
	return ip == nil ||
		ip.IsUnspecified() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast()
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

// PublicOnlyDialContext 在建立连接前解析并校验目标 IP，拒绝内网地址，
// 再按已校验 IP 拨号，消除 DNS-rebinding 窗口。
func PublicOnlyDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := resolvePublicHost(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second}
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

// NewSafeClient 返回一个禁止访问内网地址、并对重定向再次校验协议的 HTTP client。
func NewSafeClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:       PublicOnlyDialContext,
			DisableKeepAlives: true,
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
