package github

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
)

// review-2026-07-26 P1-7
//
// 两个缺陷：
//  1. state 用 cache.NoExpiration 写入 —— go-cache 的 janitor 永远不会回收这类条目，
//     而 GET /api/oauth 是未认证端点，反复请求即可让这个 map 无界增长直到 OOM。
//  2. 回调校验通过后不 Delete，state 不是一次性的（qq provider 早就做对了）。
//
// 整个 OAuth provider 层此前是 0.0% 覆盖率。

func newTestGithub() *Github {
	g := &Github{}
	g.Addition = Addition{ClientId: "cid", ClientSecret: "csecret"}
	g.stateCache = cache.New(5*time.Minute, 10*time.Minute)
	return g
}

func TestGetAuthorizationURLStoresStateWithExpiry(t *testing.T) {
	g := newTestGithub()

	authURL, state := g.GetAuthorizationURL("")
	if state == "" {
		t.Fatal("expected a non-empty state")
	}
	if len(state) < 32 {
		t.Errorf("state is only %d chars; it is the CSRF token for the whole flow", len(state))
	}

	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("authorization URL is not parsable: %v", err)
	}
	if parsed.Query().Get("state") != state {
		t.Errorf("URL state %q does not match returned state %q", parsed.Query().Get("state"), state)
	}
	if parsed.Query().Get("client_id") != "cid" {
		t.Errorf("client_id not propagated, got %q", parsed.Query().Get("client_id"))
	}

	// 关键断言：条目必须带过期时间，不能是 NoExpiration。
	_, expiry, found := g.stateCache.GetWithExpiration(state)
	if !found {
		t.Fatal("state was not stored")
	}
	if expiry.IsZero() {
		t.Fatal("state stored with cache.NoExpiration: the janitor will never reclaim it, " +
			"so unauthenticated requests to /api/oauth grow the map without bound")
	}
	if time.Until(expiry) > 10*time.Minute {
		t.Errorf("state expiry is %s away; want a short window", time.Until(expiry))
	}
}

func TestEveryAuthorizationURLGetsAFreshState(t *testing.T) {
	g := newTestGithub()
	seen := map[string]struct{}{}
	for i := 0; i < 64; i++ {
		_, state := g.GetAuthorizationURL("")
		if _, dup := seen[state]; dup {
			t.Fatalf("duplicate state generated: %q", state)
		}
		seen[state] = struct{}{}
	}
}

// state 必须是一次性的：校验通过后从缓存里消费掉。
func TestOnCallbackConsumesState(t *testing.T) {
	g := newTestGithub()
	_, state := g.GetAuthorizationURL("")

	if _, found := g.stateCache.Get(state); !found {
		t.Fatal("precondition failed: state should be stored")
	}

	// 不给 code，OnCallback 会在换 token 之前返回错误 —— 但 state 校验发生在更前面，
	// 所以这一步足以验证"消费"行为。
	_, err := g.OnCallback(nil, state, map[string]string{}, "")
	if err == nil {
		t.Fatal("expected an error when no code is provided")
	}
	if strings.Contains(err.Error(), "invalid state") {
		t.Fatalf("state should have validated before the code check, got: %v", err)
	}

	if _, found := g.stateCache.Get(state); found {
		t.Error("state must be consumed after a successful validation (replay protection)")
	}
}

func TestOnCallbackRejectsUnknownOrEmptyState(t *testing.T) {
	g := newTestGithub()

	for _, state := range []string{"", "never-issued"} {
		if _, err := g.OnCallback(nil, state, map[string]string{"code": "x"}, ""); err == nil {
			t.Errorf("OnCallback(state=%q) = nil error, want rejection", state)
		} else if !strings.Contains(err.Error(), "invalid state") {
			t.Errorf("OnCallback(state=%q) rejected with unexpected error: %v", state, err)
		}
	}
}

func TestOnCallbackRejectsAConsumedState(t *testing.T) {
	g := newTestGithub()
	_, state := g.GetAuthorizationURL("")

	_, _ = g.OnCallback(nil, state, map[string]string{}, "") // 消费掉
	_, err := g.OnCallback(nil, state, map[string]string{"code": "x"}, "")
	if err == nil || !strings.Contains(err.Error(), "invalid state") {
		t.Fatalf("a replayed state must be rejected, got: %v", err)
	}
}

func TestOnCallbackWithoutInitialisedCacheFailsClosed(t *testing.T) {
	g := &Github{}
	if _, err := g.OnCallback(nil, "anything", map[string]string{"code": "x"}, ""); err == nil {
		t.Fatal("an uninitialised provider must fail closed rather than accept the callback")
	}
}

func TestGetName(t *testing.T) {
	if got := (&Github{}).GetName(); got != "github" {
		t.Errorf("GetName() = %q, want github", got)
	}
}

type githubRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn githubRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// TestOnCallbackSendsTokenCredsInFormBodyAndRejectsZeroUserID verifies review-2026-11-30 P1-5.
func TestOnCallbackSendsTokenCredsInFormBodyAndRejectsZeroUserID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origClient := githubHTTPClient
	t.Cleanup(func() { githubHTTPClient = origClient })

	var tokenReqRawQuery, tokenReqContentType, tokenReqBody string
	githubHTTPClient = func() *http.Client {
		return &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Host, "github.com") && req.URL.Path == "/login/oauth/access_token" {
				tokenReqRawQuery = req.URL.RawQuery
				tokenReqContentType = req.Header.Get("Content-Type")
				b, _ := io.ReadAll(req.Body)
				tokenReqBody = string(b)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"gho_test"}`)),
					Request:    req,
				}, nil
			}
			// Return user JSON with ID=0 (invalid).
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":0,"login":"ghost"}`)),
				Request:    req,
			}, nil
		})}
	}

	g := newTestGithub()
	_, state := g.GetAuthorizationURL("")
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=code123&state="+state, nil)

	_, err := g.OnCallback(ctx, state, map[string]string{"code": "code123"}, "")
	if err == nil || !strings.Contains(err.Error(), "invalid GitHub user ID") {
		t.Fatalf("expected invalid GitHub user ID error, got %v", err)
	}
	if tokenReqRawQuery != "" {
		t.Fatalf("client credentials leaked into token URL query string: %q", tokenReqRawQuery)
	}
	if !strings.Contains(tokenReqContentType, "application/x-www-form-urlencoded") {
		t.Fatalf("expected form Content-Type, got %q", tokenReqContentType)
	}
	form, _ := url.ParseQuery(tokenReqBody)
	if form.Get("client_id") != "cid" || form.Get("client_secret") != "csecret" || form.Get("code") != "code123" {
		t.Fatalf("unexpected token form body: %q", tokenReqBody)
	}
}
