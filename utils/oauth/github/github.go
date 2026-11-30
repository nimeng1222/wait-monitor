package github

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/oauth/factory"
)

var githubHTTPClient = factory.HTTPClient

func init() {

}

func (g *Github) GetName() string {
	return "github"
}
func (g *Github) GetConfiguration() factory.Configuration {
	return &g.Addition
}

func (g *Github) GetAuthorizationURL(_ string) (string, string) {
	state := utils.GenerateRandomString(32) // review-fix S-L3：32 字符≈190bit 熵

	// 构建GitHub OAuth授权URL
	authURL := fmt.Sprintf(
		"https://github.com/login/oauth/authorize?client_id=%s&state=%s&scope=user:email",
		url.QueryEscape(g.Addition.ClientId),
		url.QueryEscape(state),
	)
	// 必须带过期时间。cache.NoExpiration 的条目 janitor 永远不会回收，而
	// GET /api/oauth 是未认证端点：反复请求就能让这个 map 无界增长直到 OOM。
	// generic/qq 两个 provider 用的都是 DefaultExpiration。review-2026-07-26 P1-7
	g.stateCache.Set(state, true, cache.DefaultExpiration)
	return authURL, state
}
func (g *Github) OnCallback(ctx *gin.Context, state string, query map[string]string, _ string) (factory.OidcCallback, error) {
	code := query["code"]

	// 验证state防止CSRF攻击
	// state, _ := c.Cookie("oauth_state")
	if g.stateCache == nil {
		return factory.OidcCallback{}, fmt.Errorf("state cache not initialized")
	}
	if state == "" {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	if _, ok := g.stateCache.Get(state); !ok {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	// 消费 state，使其一次性生效（与 qq provider 一致）。review-2026-07-26 P1-7
	g.stateCache.Delete(state)

	// 获取code
	//code := c.Query("code")
	if code == "" {
		return factory.OidcCallback{}, fmt.Errorf("no code provided")
	}

	// 获取访问令牌
	tokenURL := "https://github.com/login/oauth/access_token"
	data := url.Values{
		"client_id":     {g.Addition.ClientId},
		"client_secret": {g.Addition.ClientSecret},
		"code":          {code},
	}

	requestCtx, cancel := factory.RequestContext(ctx.Request.Context())
	defer cancel()
	client := githubHTTPClient()
	// review-2026-11-30 P1-5: send client_id/client_secret/code in the POST form body
	// instead of URL query string so credentials do not leak into URLs or transport errors.
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to prepare access token request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to get access token: %s", utils.DataMasking(err.Error(), []string{g.Addition.ClientSecret, g.Addition.ClientId}))
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
	}

	if err := factory.DecodeJSONResponse(resp, &tokenResp); err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to parse access token response: %s", utils.DataMasking(err.Error(), []string{g.Addition.ClientSecret, g.Addition.ClientId}))
	}
	if tokenResp.AccessToken == "" {
		return factory.OidcCallback{}, fmt.Errorf("access token response did not contain an access token")
	}

	// 获取用户信息
	userReq, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to prepare user info request")
	}
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userReq.Header.Set("Accept", "application/json")

	userResp, err := client.Do(userReq)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to get user info: %v", err)
	}

	var githubUser GitHubUser
	if err := factory.DecodeJSONResponse(userResp, &githubUser); err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to parse user info response: %v", err)
	}
	// review-2026-11-30 P1-5: reject missing/non-positive GitHub user IDs.
	if githubUser.ID <= 0 {
		return factory.OidcCallback{}, fmt.Errorf("invalid GitHub user ID")
	}

	return factory.OidcCallback{UserId: fmt.Sprintf("%d", githubUser.ID)}, nil
}
func (g *Github) Init() error {
	g.stateCache = cache.New(time.Minute*5, time.Minute*10)
	return nil
}
func (g *Github) Destroy() error {
	g.stateCache.Flush()
	return nil
}

var _ factory.IOidcProvider = (*Github)(nil)
