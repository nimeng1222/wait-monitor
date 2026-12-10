// Package proxytrust provides the single source of truth for reverse proxy peer
// trust and forwarded scheme header parsing across HTTP (utils/gin.go),
// WebSocket (ws/origin.go), and Gin engine setup (cmd/server.go).
// review-2026-12-10
package proxytrust

import (
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
)

const (
	EnvTrustedProxies    = "WAIT_TRUSTED_PROXIES"
	EnvTrustProxyHeaders = "WAIT_TRUST_PROXY_HEADERS"
)

func parseTrustedProxiesEnv(raw string) ([]string, []netip.Prefix) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var entries []string
	var prefixes []netip.Prefix
	for _, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			norm := netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits())
			if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
				norm = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			entries = append(entries, norm.Masked().String())
			prefixes = append(prefixes, norm.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			unmapped := addr.Unmap()
			entries = append(entries, unmapped.String())
			prefixes = append(prefixes, netip.PrefixFrom(unmapped, unmapped.BitLen()))
			continue
		}
		slog.Warn("ignoring invalid entry in WAIT_TRUSTED_PROXIES", slog.String("entry", entry))
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return entries, prefixes
}

// TrustedProxiesFromEnv parses WAIT_TRUSTED_PROXIES (comma-separated IPs/CIDRs).
// Invalid entries are logged and ignored. Returns nil when unset or no valid entries exist.
// review-2026-12-10
func TrustedProxiesFromEnv() []string {
	entries, _ := parseTrustedProxiesEnv(os.Getenv(EnvTrustedProxies))
	return entries
}

// IsTrustedProxyPeer reports whether remoteAddr is a trusted reverse proxy peer.
// Fail-closed: empty remoteAddr ALWAYS returns false.
// Returns true ONLY when:
//   - WAIT_TRUST_PROXY_HEADERS=true, OR
//   - peer IP matches WAIT_TRUSTED_PROXIES, OR
//   - WAIT_TRUSTED_PROXIES is unset/empty and peer IP is loopback (127.0.0.0/8 or ::1).
//
// Arbitrary RFC1918 private IPs are NOT trusted by default.
// review-2026-12-10
func IsTrustedProxyPeer(remoteAddr string) bool {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if remoteAddr == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv(EnvTrustProxyHeaders)), "true") {
		return true
	}

	host := remoteAddr
	if parsedHost, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()

	rawProxies := strings.TrimSpace(os.Getenv(EnvTrustedProxies))
	if rawProxies != "" {
		_, prefixes := parseTrustedProxiesEnv(rawProxies)
		for _, prefix := range prefixes {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}

	return addr.IsLoopback()
}

// ParseForwardedProto parses single or comma-separated multi-hop X-Forwarded-Proto
// header values consistently, returning "http", "https", or "".
// review-2026-12-10
func ParseForwardedProto(header string) string {
	first, _, _ := strings.Cut(header, ",")
	switch strings.ToLower(strings.TrimSpace(first)) {
	case "http":
		return "http"
	case "https":
		return "https"
	default:
		return ""
	}
}
