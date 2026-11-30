package generic

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestInitRequiresHTTPSProviderURLs(t *testing.T) {
	base := Addition{
		AuthURL:     "https://provider.example/authorize",
		TokenURL:    "https://provider.example/token",
		UserInfoURL: "https://provider.example/userinfo",
	}
	for name, mutate := range map[string]func(*Addition){
		"auth":     func(a *Addition) { a.AuthURL = "http://provider.example/authorize" },
		"token":    func(a *Addition) { a.TokenURL = "http://provider.example/token" },
		"userinfo": func(a *Addition) { a.UserInfoURL = "http://provider.example/userinfo" },
	} {
		t.Run(name, func(t *testing.T) {
			addition := base
			mutate(&addition)
			if err := (&Generic{Addition: addition}).Init(); err == nil {
				t.Fatal("expected plaintext OAuth URL to be rejected")
			}
		})
	}
}

type genericRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn genericRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// TestGenericOnCallbackRejectsNilOrBlankUserID verifies review-2026-11-30 P1-5.
func TestGenericOnCallbackRejectsNilOrBlankUserID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origClient := genericHTTPClient
	t.Cleanup(func() { genericHTTPClient = origClient })

	for _, tc := range []struct {
		name     string
		userJSON string
	}{
		{"null", `{"sub":null}`},
		{"empty", `{"sub":""}`},
		{"whitespace", `{"sub":"   "}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genericHTTPClient = func() *http.Client {
				return &http.Client{Transport: genericRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/token" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok"}`)),
							Request:    req,
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(tc.userJSON)),
						Request:    req,
					}, nil
				})}
			}

			g := &Generic{
				Addition: Addition{
					ClientId:     "cid",
					ClientSecret: "sec",
					AuthURL:      "https://idp.example/auth",
					TokenURL:     "https://idp.example/token",
					UserInfoURL:  "https://idp.example/userinfo",
					UserIDField:  "sub",
				},
			}
			if err := g.Init(); err != nil {
				t.Fatal(err)
			}
			defer g.Destroy()

			_, state := g.GetAuthorizationURL("https://panel.example/api/oauth_callback")
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodGet, "/api/oauth_callback?code=c&state="+state, nil)
			if _, err := g.OnCallback(ctx, state, map[string]string{"code": "c"}, "https://panel.example/api/oauth_callback"); err == nil {
				t.Fatalf("expected %s user id to be rejected", tc.name)
			}
		})
	}
}
