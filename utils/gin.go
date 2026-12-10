package utils

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/utils/proxytrust"
)

// forceSecureCookies 允许运维在 TLS 终止型反向代理后强制所有 Cookie 带 Secure 标志
// （review-fix S-M1）。当代理位于公网 IP 且未设 WAIT_TRUST_PROXY_HEADERS 时，GetScheme
// 会判为 http 导致会话/CSRF Cookie 缺 Secure；此开关提供与代理拓扑无关的兜底。
var forceSecureCookies = func() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_FORCE_SECURE_COOKIES")), "true")
}

// TrustedProxiesFromEnv parses WAIT_TRUSTED_PROXIES (comma-separated IPs/CIDRs).
// Invalid entries are logged and ignored. review-2026-12-10
func TrustedProxiesFromEnv() []string {
	return proxytrust.TrustedProxiesFromEnv()
}

// IsTrustedProxyPeer reports whether remoteAddr is a trusted reverse proxy peer
// using the unified proxytrust policy (fail-closed on empty remoteAddr; loopback-only
// default when WAIT_TRUSTED_PROXIES is unset). review-2026-12-10
func IsTrustedProxyPeer(remoteAddr string) bool {
	return proxytrust.IsTrustedProxyPeer(remoteAddr)
}

// ParseForwardedProto parses single or comma-separated multi-hop X-Forwarded-Proto
// header values consistently across HTTP and WebSocket handlers. review-2026-12-10
func ParseForwardedProto(header string) string {
	return proxytrust.ParseForwardedProto(header)
}

// https://github.com/labstack/echo/blob/98ca08e7dd64075b858e758d6693bf9799340756/context.go#L275-L294
func GetScheme(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return "http"
	}
	// Can't use `r.Request.URL.Scheme`
	// See: https://groups.google.com/forum/#!topic/golang-nuts/pMUkBlQBDF0
	if c.Request.TLS != nil {
		return "https"
	}
	if IsTrustedProxyPeer(c.Request.RemoteAddr) {
		if scheme := ParseForwardedProto(c.Request.Header.Get("X-Forwarded-Proto")); scheme != "" {
			return scheme
		}
		if scheme := ParseForwardedProto(c.Request.Header.Get("X-Forwarded-Protocol")); scheme != "" {
			return scheme
		}
		if ssl := strings.ToLower(strings.TrimSpace(c.Request.Header.Get("X-Forwarded-Ssl"))); ssl == "on" {
			return "https"
		}
		if scheme := ParseForwardedProto(c.Request.Header.Get("X-Url-Scheme")); scheme != "" {
			return scheme
		}
	}
	return "http"
}

func isValidRequestHost(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
		switch r {
		case '/', '\\', '@', '?', '#', ';':
			return false
		}
	}
	if h, port, err := net.SplitHostPort(host); err == nil {
		if h == "" || port == "" {
			return false
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	// Bare IPv6 literal must be bracketed if it contains colons.
	if strings.Contains(host, ":") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return false
		}
		return net.ParseIP(strings.Trim(host, "[]")) != nil
	}
	return true
}

// GetCallbackURL returns the OAuth callback URL. Prefers WAIT_PUBLIC_URL when set
// and valid; otherwise validates c.Request.Host to reject host-header injection.
// review-2026-12-10
func GetCallbackURL(c *gin.Context) string {
	if rawPublicURL := strings.TrimSpace(os.Getenv("WAIT_PUBLIC_URL")); rawPublicURL != "" {
		parsed, err := url.Parse(rawPublicURL)
		if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
			parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" &&
			isValidRequestHost(parsed.Host) {
			basePath := strings.TrimRight(parsed.Path, "/")
			return parsed.Scheme + "://" + parsed.Host + basePath + "/api/oauth_callback"
		}
		slog.Warn("ignoring invalid WAIT_PUBLIC_URL", slog.String("value", rawPublicURL))
	}
	if c == nil || c.Request == nil {
		return ""
	}
	host := strings.TrimSpace(c.Request.Host)
	if !isValidRequestHost(host) {
		return ""
	}
	scheme := GetScheme(c)
	return scheme + "://" + host + "/api/oauth_callback"
}

// IsSecure 根据请求判断是否使用 HTTPS
func IsSecure(c *gin.Context) bool {
	return GetScheme(c) == "https"
}

// SetCookieSameSite 设置带有正确 Secure 和 SameSite 属性的 Cookie。
// sameSite: http.SameSiteStrictMode, http.SameSiteLaxMode 等
func SetCookieSameSite(c *gin.Context, name, value string, maxAge int, path, domain string, httpOnly bool, sameSite http.SameSite) {
	secure := IsSecure(c) || forceSecureCookies()
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     name,
		Value:    value,
		MaxAge:   maxAge,
		Path:     path,
		Domain:   domain,
		Secure:   secure,
		HttpOnly: httpOnly,
		SameSite: sameSite,
	})
}
