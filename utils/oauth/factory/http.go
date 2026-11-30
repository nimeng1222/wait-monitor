package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/wait/wait/utils/httpguard"
)

const (
	DefaultHTTPTimeout = 15 * time.Second
	MaxResponseBytes   = 1 << 20

	// oauthAllowPrivateEndpointsEnv 允许 OAuth 出站访问私网/回环地址。
	// 默认关闭：generic provider 的 AuthURL/TokenURL/UserInfoURL 由管理员填写，
	// 出站必须默认拒绝内网与云元数据地址，避免"管理员权限被弱化利用"时
	// 成为进入内网的一跳（review-2026-10-25 D4）。自建内网 IdP（公司 Keycloak
	// 等）需要显式开启，启动时会打印 [DANGER] 提示。
	oauthAllowPrivateEndpointsEnv = "WAIT_OAUTH_ALLOW_PRIVATE_ENDPOINTS"
)

// AllowPrivateOAuthEndpoints 报告是否显式允许 OAuth 访问私网端点（供启动日志告警）。
func AllowPrivateOAuthEndpoints() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(oauthAllowPrivateEndpointsEnv)), "true")
}

func oauthDialContext() func(ctx context.Context, network, address string) (net.Conn, error) {
	if AllowPrivateOAuthEndpoints() {
		dialer := &net.Dialer{Timeout: 30 * time.Second}
		return dialer.DialContext
	}
	return httpguard.PublicOnlyDialContext
}

var sharedHTTPClient = NewHTTPClient(DefaultHTTPTimeout)

type boundedTransport struct {
	*http.Transport
	maxResponseBytes int64
}

type limitedResponseBody struct {
	io.Reader
	io.Closer
}

func (t *boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > t.maxResponseBytes {
		resp.Body.Close()
		return nil, fmt.Errorf("OAuth response exceeds %d bytes", t.maxResponseBytes)
	}
	resp.Body = &limitedResponseBody{
		Reader: io.LimitReader(resp.Body, t.maxResponseBytes+1),
		Closer: resp.Body,
	}
	return resp, nil
}

// NewHTTPClient returns the bounded client shared by OAuth providers. The
// transport limits connection-pool growth while the client timeout remains a
// fallback for callers that do not provide a context deadline.
func NewHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// review-2026-11-30 P2-2: disable environment HTTP proxies so HTTP_PROXY/HTTPS_PROXY
	// cannot bypass PublicOnlyDialContext SSRF protection.
	transport.Proxy = nil
	// 出站拨号统一走 httpguard：解析后校验地址、按已校验 IP 连接（防 DNS
	// rebinding），默认拒绝内网/回环/云元数据网段。review-2026-10-25 D4
	transport.DialContext = oauthDialContext()
	transport.MaxIdleConns = 16
	transport.MaxIdleConnsPerHost = 4
	transport.MaxConnsPerHost = 8
	transport.IdleConnTimeout = 30 * time.Second
	transport.TLSHandshakeTimeout = 5 * time.Second
	transport.ResponseHeaderTimeout = 10 * time.Second
	transport.ExpectContinueTimeout = time.Second
	return &http.Client{
		Timeout: timeout,
		Transport: &boundedTransport{
			Transport:        transport,
			maxResponseBytes: MaxResponseBytes,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to non-http(s) scheme is not allowed")
			}
			if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("redirect from https to http is not allowed")
			}
			if len(via) > 0 && !strings.EqualFold(via[len(via)-1].URL.Host, req.URL.Host) {
				return fmt.Errorf("cross-origin OAuth redirect is not allowed")
			}
			return nil
		},
	}
}

func HTTPClient() *http.Client {
	return sharedHTTPClient
}

func RequestContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, DefaultHTTPTimeout)
}

func DecodeJSONResponse(resp *http.Response, dst any) error {
	if resp == nil || resp.Body == nil {
		return fmt.Errorf("empty OAuth response")
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("OAuth provider returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read OAuth response: %w", err)
	}
	if len(body) > MaxResponseBytes {
		return fmt.Errorf("OAuth response exceeds %d bytes", MaxResponseBytes)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("parse OAuth response: %w", err)
	}
	return nil
}
