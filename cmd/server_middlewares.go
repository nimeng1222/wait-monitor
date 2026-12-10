package cmd

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/ws"
)

const (
	// img-src 不含裸 https:（review-2026-07-21 F2）：OS 图标已自托管，前端无外链图片，
	// 收紧为仅同源 + data:/blob:（内联图、本地预览）。
	// review-2026-09-20 R09: exact FX hosts, never arbitrary HTTPS.
	// review-2026-12-10 M-H5: include form-action 'self' to prevent form exfiltration.
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' ws: wss: https://api.frankfurter.dev https://api.frankfurter.app; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'"
)

// DynamicCORSMiddleware returns a gin middleware that conditionally applies CORS
// headers when DynamicCorsEnabled is set to true. It validates the Origin header
// against the allowlist defined in the ws package.
func DynamicCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if DynamicCorsEnabled.Load() {
			// review-2026-12-10: always emit Vary: Origin when dynamic CORS is enabled,
			// even for non-allowlisted origins, to prevent cache poisoning.
			c.Header("Vary", "Origin")
			origin := c.GetHeader("Origin")
			if origin != "" && ws.OriginInCORSAllowlist(origin) {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Access-Control-Allow-Credentials", "true")
			}
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Origin, Content-Length, Content-Type, Authorization, Accept, X-CSRF-Token, X-Requested-With, Set-Cookie")
			c.Header("Access-Control-Expose-Headers", "Content-Length, Authorization, Set-Cookie")
			c.Header("Access-Control-Max-Age", "43200")
			if c.Request.Method == "OPTIONS" {
				if origin != "" && !ws.OriginInCORSAllowlist(origin) {
					c.AbortWithStatus(403)
					return
				}
				c.AbortWithStatus(204)
				return
			}
		}
		c.Next()
	}
}

// SecurityHeadersMiddleware sets Cache-Control for /api paths and Content-Security-Policy
// for all responses, plus baseline security headers (HSTS / nosniff / Referrer-Policy /
// X-Frame-Options) that were previously missing (review M3).
func SecurityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(c.Request.URL.Path) >= 4 && c.Request.URL.Path[:4] == "/api" {
			c.Header("Cache-Control", "no-store")
		}
		c.Header("Content-Security-Policy", defaultContentSecurityPolicy)
		// HSTS 仅在 https 链路下发，避免 HTTP 下把用户锁死。
		if utils.IsSecure(c) {
			c.Header("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		}
		// 无条件 baseline 头，与 CSP frame-ancestors 'self' 配套兜底。
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		// SAMEORIGIN 与 CSP frame-ancestors 'self' 对齐（DENY 会连 self-framing 也禁掉）。
		c.Header("X-Frame-Options", "SAMEORIGIN")
		c.Next()
	}
}

// pingDatabase verifies database connectivity with a 2-second timeout.
// Declared as a variable so tests can substitute a stub implementation.
var pingDatabase = func(ctx context.Context) error {
	db, err := dbcore.GetDB()
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return sqlDB.PingContext(pingCtx)
}

// pingHandler is the /ping health check endpoint.
func pingHandler(c *gin.Context) {
	if err := pingDatabase(c.Request.Context()); err != nil {
		c.String(http.StatusServiceUnavailable, "unhealthy")
		return
	}
	c.String(http.StatusOK, "pong")
}
