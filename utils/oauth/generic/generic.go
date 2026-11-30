package generic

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

var genericHTTPClient = factory.HTTPClient

func (g *Generic) GetName() string {
	return "generic"
}
func (g *Generic) GetConfiguration() factory.Configuration {
	return &g.Addition
}

func (g *Generic) GetAuthorizationURL(redirectURI string) (string, string) {
	state := utils.GenerateRandomString(32) // review-fix S-L3：32 字符≈190bit 熵

	// 构建GitHub OAuth授权URL
	authURL := fmt.Sprintf(
		"%s?client_id=%s&state=%s&scope=%s&redirect_uri=%s&response_type=code",
		g.Addition.AuthURL,
		url.QueryEscape(g.Addition.ClientId),
		url.QueryEscape(state),
		url.QueryEscape(g.Addition.Scope),
		url.QueryEscape(redirectURI),
	)
	g.stateCache.Set(state, true, cache.DefaultExpiration)
	return authURL, state
}
func (g *Generic) OnCallback(ctx *gin.Context, state string, query map[string]string, callbackURI string) (factory.OidcCallback, error) {
	code := query["code"]

	// 验证state防止CSRF攻击
	if g.stateCache == nil {
		return factory.OidcCallback{}, fmt.Errorf("state cache not initialized")
	}
	if state == "" {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	if _, ok := g.stateCache.Get(state); !ok {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	// 消费 state，使其一次性生效（与 github/qq provider 一致）。
	// 少了这一步，同一个 callback URL 在缓存有效期内可被反复重放。
	// review-2026-07-26 复审
	g.stateCache.Delete(state)

	// 获取code
	if code == "" {
		return factory.OidcCallback{}, fmt.Errorf("no code provided")
	}

	// 获取访问令牌
	data := url.Values{
		"client_id":     {g.Addition.ClientId},
		"client_secret": {g.Addition.ClientSecret},
		"code":          {code},
		"redirect_uri":  {callbackURI},
		"grant_type":    {"authorization_code"},
	}

	requestCtx := ctx.Request.Context()
	requestCtx, cancel := factory.RequestContext(requestCtx)
	defer cancel()
	client := genericHTTPClient()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, g.Addition.TokenURL, strings.NewReader(data.Encode()))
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
	}

	if err := factory.DecodeJSONResponse(resp, &tokenResp); err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to parse access token response: %s", utils.DataMasking(err.Error(), []string{g.Addition.ClientSecret, g.Addition.ClientId}))
	}
	if tokenResp.AccessToken == "" {
		return factory.OidcCallback{}, fmt.Errorf("access token response did not contain an access token")
	}

	// 获取用户信息
	userReq, err := http.NewRequestWithContext(requestCtx, http.MethodGet, g.Addition.UserInfoURL, nil)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to prepare user info request")
	}
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userReq.Header.Set("Accept", "application/json")

	userResp, err := client.Do(userReq)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to get user info: %v", err)
	}

	var user map[string]interface{}
	if err := factory.DecodeJSONResponse(userResp, &user); err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to parse user info response: %v", err)
	}

	userId, ok := user[g.Addition.UserIDField]
	if !ok || userId == nil {
		return factory.OidcCallback{}, fmt.Errorf("user id field '%s' not found in user info response", g.Addition.UserIDField)
	}
	// review-2026-11-30 P1-5: reject empty/whitespace user IDs before building sso_id.
	formattedUserID := strings.TrimSpace(fmt.Sprintf("%v", userId))
	if formattedUserID == "" {
		return factory.OidcCallback{}, fmt.Errorf("empty user id field '%s' in user info response", g.Addition.UserIDField)
	}

	return factory.OidcCallback{UserId: formattedUserID}, nil
}
func (g *Generic) Init() error {
	for name, rawURL := range map[string]string{
		"auth_url": g.Addition.AuthURL, "token_url": g.Addition.TokenURL, "user_info_url": g.Addition.UserInfoURL,
	} {
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Hostname() == "" || parsed.Scheme != "https" || parsed.User != nil {
			return fmt.Errorf("%s must be an HTTPS URL without credentials", name)
		}
	}
	g.stateCache = cache.New(time.Minute*5, time.Minute*10)
	return nil
}
func (g *Generic) Destroy() error {
	g.stateCache.Flush()
	return nil
}

var _ factory.IOidcProvider = (*Generic)(nil)
