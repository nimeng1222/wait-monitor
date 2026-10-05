package api

import (
	"strings"
	"testing"
)

// review-2026-07-26 P1-4
//
// "/api/recent" 曾经在 publicPaths 里。PrivateSiteMiddleware 是前缀匹配，且在
// privateSite 判断**之前**就 c.Next()，所以私有站点模式对该端点完全无效：
// 任何知道节点 UUID 的人不带 cookie 也能读到完整实时遥测（CPU/内存/磁盘/负载/
// 网络计数器/进程与连接数）。它的同类接口都不在白名单里，行为本就不一致。

func TestRecentEndpointIsNotPublicAllowlisted(t *testing.T) {
	for _, p := range publicPaths {
		if strings.HasPrefix("/api/recent/some-uuid", p) {
			t.Fatalf("/api/recent is still covered by publicPaths entry %q; private-site mode would not protect it", p)
		}
	}
}

// 同类的遥测端点都必须一并受私有站点保护。
func TestTelemetryEndpointsAreNotPublicAllowlisted(t *testing.T) {
	protected := []string{
		"/api/recent/abc",
		"/api/nodes",
		"/api/records/load",
		"/api/records/ping",
		"/api/task/ping",
		"/api/rpc2",
		"/api/clients",
		"/api/mjpeg_live",
	}
	for _, path := range protected {
		for _, p := range publicPaths {
			if strings.HasPrefix(path, p) {
				t.Errorf("%s is allowlisted via %q; private-site mode will not protect it", path, p)
			}
		}
	}
}

// 反向保护：登录与 OAuth 必须留在白名单里，否则私有站点会把人锁在门外。
func TestAuthEndpointsRemainPublicAllowlisted(t *testing.T) {
	required := []string{
		"/api/login",
		"/api/me",
		"/api/public",
		"/api/version",
		"/api/oauth",
		"/api/oauth_callback",
		"/api/oauth/2fa",
		"/ping",
	}
	for _, path := range required {
		allowed := false
		for _, p := range publicPaths {
			if strings.HasPrefix(path, p) {
				allowed = true
				break
			}
		}
		if !allowed {
			t.Errorf("%s must stay in publicPaths, otherwise private-site mode locks users out of signing in", path)
		}
	}
}
