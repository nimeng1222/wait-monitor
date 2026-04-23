package ws

import (
	"net/http"
	"net/url"
	"os"
	"strings"
)

func corsAllowlistRaw() string {
	return os.Getenv("WAIT_CORS_ALLOWLIST")
}

func OriginCheckDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_WS_DISABLE_ORIGIN")), "true")
}

func originMatchesHost(origin, host string) bool {
	originURL, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return originURL.Host == host
}

// OriginInCORSAllowlist returns whether the origin is explicitly allowlisted
// for cross-origin browser access.
func OriginInCORSAllowlist(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	for _, candidate := range strings.Split(corsAllowlistRaw(), ",") {
		if strings.TrimSpace(candidate) == origin {
			return true
		}
	}
	return false
}

// CheckOriginWithCORS applies same-origin protection by default and optionally
// permits explicit cross-origin browser access when CORS is enabled.
func CheckOriginWithCORS(r *http.Request, allowCors bool) bool {
	if OriginCheckDisabled() {
		return true
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	if originMatchesHost(origin, r.Host) {
		return true
	}
	if !allowCors {
		return false
	}
	return OriginInCORSAllowlist(origin)
}

func CheckOrigin(r *http.Request) bool {
	return CheckOriginWithCORS(r, false)
}

// CheckAgentOrigin 允许无 Origin 的非浏览器 agent 请求，
// 同时对携带 Origin 的请求应用同源校验，避免浏览器跨站接入。
func CheckAgentOrigin(r *http.Request) bool {
	if OriginCheckDisabled() {
		return true
	}
	if r.Header.Get("Origin") == "" {
		return true
	}
	return CheckOriginWithCORS(r, false)
}
