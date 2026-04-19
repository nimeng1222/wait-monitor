package ws

import (
	"net/http"
	"net/url"
	"os"
	"strings"
)

func CheckOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	// 显式关闭校验
	if strings.EqualFold(os.Getenv("WAIT_WS_DISABLE_ORIGIN"), "true") {
		return true
	}
	if origin == "" {
		return false
	}
	host := r.Host
	originUrl, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return originUrl.Host == host
}

// CheckAgentOrigin 允许无 Origin 的非浏览器 agent 请求，
// 同时对携带 Origin 的请求应用同源校验，避免浏览器跨站接入。
func CheckAgentOrigin(r *http.Request) bool {
	if strings.EqualFold(os.Getenv("WAIT_WS_DISABLE_ORIGIN"), "true") {
		return true
	}
	if r.Header.Get("Origin") == "" {
		return true
	}
	return CheckOrigin(r)
}
