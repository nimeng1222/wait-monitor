package utils

import (
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

var trustForwardedSchemeHeaders = func() bool {
	return strings.EqualFold(os.Getenv("WAIT_TRUST_PROXY_HEADERS"), "true")
}

// forceSecureCookies 允许运维在 TLS 终止型反向代理后强制所有 Cookie 带 Secure 标志
// （review-fix S-M1）。当代理位于公网 IP 且未设 WAIT_TRUST_PROXY_HEADERS 时，GetScheme
// 会判为 http 导致会话/CSRF Cookie 缺 Secure；此开关提供与代理拓扑无关的兜底。
var forceSecureCookies = func() bool {
	return strings.EqualFold(os.Getenv("WAIT_FORCE_SECURE_COOKIES"), "true")
}

func isTrustedForwardedSchemePeer(remoteAddr string) bool {
	if trustForwardedSchemeHeaders() {
		return true
	}
	remoteAddr = strings.TrimSpace(remoteAddr)
	if remoteAddr == "" {
		return true
	}

	host := remoteAddr
	if parsedHost, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func normalizedForwardedScheme(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "http":
		return "http"
	case "https":
		return "https"
	default:
		return ""
	}
}

// https://github.com/labstack/echo/blob/98ca08e7dd64075b858e758d6693bf9799340756/context.go#L275-L294
func GetScheme(c *gin.Context) string {
	// Can't use `r.Request.URL.Scheme`
	// See: https://groups.google.com/forum/#!topic/golang-nuts/pMUkBlQBDF0
	if c.Request.TLS != nil {
		return "https"
	}
	if isTrustedForwardedSchemePeer(c.Request.RemoteAddr) {
		if scheme := normalizedForwardedScheme(c.Request.Header.Get("X-Forwarded-Proto")); scheme != "" {
			return scheme
		}
		if scheme := normalizedForwardedScheme(c.Request.Header.Get("X-Forwarded-Protocol")); scheme != "" {
			return scheme
		}
		if ssl := strings.ToLower(strings.TrimSpace(c.Request.Header.Get("X-Forwarded-Ssl"))); ssl == "on" {
			return "https"
		}
		if scheme := normalizedForwardedScheme(c.Request.Header.Get("X-Url-Scheme")); scheme != "" {
			return scheme
		}
	}
	return "http"
}

func GetCallbackURL(c *gin.Context) string {
	scheme := GetScheme(c)
	host := c.Request.Host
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
