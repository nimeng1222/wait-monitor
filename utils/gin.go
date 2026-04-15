package utils

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// https://github.com/labstack/echo/blob/98ca08e7dd64075b858e758d6693bf9799340756/context.go#L275-L294
func GetScheme(c *gin.Context) string {
	// Can't use `r.Request.URL.Scheme`
	// See: https://groups.google.com/forum/#!topic/golang-nuts/pMUkBlQBDF0
	if c.Request.TLS != nil {
		return "https"
	}
	if scheme := c.Request.Header.Get("X-Forwarded-Proto"); scheme != "" {
		return scheme
	}
	if scheme := c.Request.Header.Get("X-Forwarded-Protocol"); scheme != "" {
		return scheme
	}
	if ssl := c.Request.Header.Get("X-Forwarded-Ssl"); ssl == "on" {
		return "https"
	}
	if scheme := c.Request.Header.Get("X-Url-Scheme"); scheme != "" {
		return scheme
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
	secure := IsSecure(c)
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
