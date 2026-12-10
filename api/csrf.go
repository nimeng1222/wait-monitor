package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/utils"
)

const (
	csrfCookieName = "csrf_token"
	csrfHeaderName = "X-CSRF-Token"
)

func generateCSRFToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func EnsureCSRFCookie(c *gin.Context) error {
	if token, err := c.Cookie(csrfCookieName); err == nil && strings.TrimSpace(token) != "" {
		return nil
	}

	return RotateCSRFCookie(c)
}

// RotateCSRFCookie always generates and sets a fresh csrf_token cookie,
// eliminating pre-auth CSRF token fixation across login and OAuth boundaries.
// review-2026-12-10
func RotateCSRFCookie(c *gin.Context) error {
	token, err := generateCSRFToken()
	if err != nil {
		return err
	}
	utils.SetCookieSameSite(c, csrfCookieName, token, 2592000, "/", "", false, http.SameSiteStrictMode)
	return nil
}

func ClearCSRFCookie(c *gin.Context) {
	utils.SetCookieSameSite(c, csrfCookieName, "", -1, "/", "", false, http.SameSiteStrictMode)
}

func RequireCSRF() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			c.Next()
			return
		}

		if _, ok := c.Get("api_key"); ok {
			c.Next()
			return
		}

		if _, err := c.Cookie("session_token"); err != nil {
			c.Next()
			return
		}

		cookieToken, err := c.Cookie(csrfCookieName)
		if err != nil || strings.TrimSpace(cookieToken) == "" {
			RespondError(c, http.StatusForbidden, "CSRF token missing")
			c.Abort()
			return
		}

		headerToken := strings.TrimSpace(c.GetHeader(csrfHeaderName))
		if headerToken == "" || subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookieToken)) != 1 {
			RespondError(c, http.StatusForbidden, "CSRF token invalid")
			c.Abort()
			return
		}

		c.Next()
	}
}
