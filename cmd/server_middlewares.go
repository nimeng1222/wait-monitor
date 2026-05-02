package cmd

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/ws"
)

const (
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
)

// DynamicCORSMiddleware returns a gin middleware that conditionally applies CORS
// headers when DynamicCorsEnabled is set to true. It validates the Origin header
// against the allowlist defined in the ws package.
func DynamicCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if DynamicCorsEnabled.Load() {
			origin := c.GetHeader("Origin")
			if origin != "" && ws.OriginInCORSAllowlist(origin) {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Vary", "Origin")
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
// for all responses.
func SecurityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(c.Request.URL.Path) >= 4 && c.Request.URL.Path[:4] == "/api" {
			c.Header("Cache-Control", "no-store")
		}
		c.Header("Content-Security-Policy", defaultContentSecurityPolicy)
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
