package cloudflare

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/oauth/factory"
)

var (
	cloudflareTeamLabelPattern  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	cloudflareTeamDomainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.cloudflareaccess\.com$`)
)

// normalizeCloudflareTeamDomain validates TeamDomain to prevent SSRF or URL
// injection when constructing the Cloudflare Access certs/issuer endpoint.
// review-2026-12-10
func normalizeCloudflareTeamDomain(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", fmt.Errorf("team_domain is required")
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Scheme != "https" || parsed.User != nil ||
			parsed.RawQuery != "" || parsed.Fragment != "" ||
			(parsed.Path != "" && parsed.Path != "/") || parsed.Port() != "" {
			return "", fmt.Errorf("invalid Cloudflare Access team_domain")
		}
		host := strings.ToLower(parsed.Hostname())
		if !cloudflareTeamDomainPattern.MatchString(host) {
			return "", fmt.Errorf("team_domain must be a valid *.cloudflareaccess.com domain")
		}
		return "https://" + host, nil
	}
	trimmed = strings.TrimSuffix(trimmed, "/")
	if cloudflareTeamLabelPattern.MatchString(trimmed) {
		return "https://" + trimmed + ".cloudflareaccess.com", nil
	}
	if cloudflareTeamDomainPattern.MatchString(trimmed) {
		return "https://" + trimmed, nil
	}
	return "", fmt.Errorf("invalid Cloudflare Access team_domain")
}

func (c *Cloudflare) GetName() string {
	return "CloudflareAccess"
}

func (c *Cloudflare) GetConfiguration() factory.Configuration {
	return &c.Addition
}

func (c *Cloudflare) GetAuthorizationURL(redirectURI string) (string, string) {
	// 生成 state
	state := utils.GenerateRandomString(32) // review-fix S-L3：原 8 字符熵偏低，提到 32
	// review-2026-11-30 P1-5: persist one-time server-side state matching GitHub/Generic.
	if c.stateCache != nil {
		c.stateCache.Set(state, true, cache.DefaultExpiration)
	}
	// 将 state 作为参数附加到回调 URL
	sep := "?"
	if strings.Contains(redirectURI, "?") {
		sep = "&"
	}
	authURL := fmt.Sprintf("%s%sstate=%s", redirectURI, sep, state)
	return authURL, state
}

func (c *Cloudflare) OnCallback(ctx *gin.Context, state string, query map[string]string, callbackURI string) (factory.OidcCallback, error) {
	// review-2026-11-30 P1-5: validate and consume server-side one-time state.
	if c.stateCache == nil {
		return factory.OidcCallback{}, fmt.Errorf("state cache not initialized")
	}
	if state == "" {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	if _, ok := c.stateCache.Get(state); !ok {
		return factory.OidcCallback{}, fmt.Errorf("invalid state")
	}
	c.stateCache.Delete(state)

	// 从请求头中获取 Cloudflare Access JWT
	accessJWT := ctx.GetHeader("Cf-Access-Jwt-Assertion")
	if accessJWT == "" {
		return factory.OidcCallback{}, fmt.Errorf("no Cloudflare Access JWT found")
	}

	// 验证 JWT
	teamDomain, err := normalizeCloudflareTeamDomain(c.Addition.TeamDomain)
	if err != nil {
		return factory.OidcCallback{}, err
	}

	certsURL := fmt.Sprintf("%s/cdn-cgi/access/certs", teamDomain)

	config := &oidc.Config{
		ClientID: c.Addition.PolicyAUD,
	}

	requestCtx, cancel := factory.RequestContext(ctx.Request.Context())
	defer cancel()
	requestCtx = oidc.ClientContext(requestCtx, factory.HTTPClient())
	keySet := oidc.NewRemoteKeySet(requestCtx, certsURL)
	verifier := oidc.NewVerifier(teamDomain, keySet, config)

	// 验证 token
	idToken, err := verifier.Verify(requestCtx, accessJWT)
	if err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to verify Cloudflare Access token: %w", err)
	}

	// 提取用户信息
	var claims struct {
		// Email string `json:"email"`
		Sub string `json:"sub"`
	}

	if err := idToken.Claims(&claims); err != nil {
		return factory.OidcCallback{}, fmt.Errorf("failed to extract claims from token: %w", err)
	}
	// review-2026-11-30 P1-5: reject empty subject claims before building sso_id.
	sub := strings.TrimSpace(claims.Sub)
	if sub == "" {
		return factory.OidcCallback{}, fmt.Errorf("empty sub claim in Cloudflare Access token")
	}

	// 使用 sub 作为用户 ID
	return factory.OidcCallback{UserId: sub}, nil
}

func (c *Cloudflare) Init() error {
	if _, err := normalizeCloudflareTeamDomain(c.Addition.TeamDomain); err != nil {
		return err
	}
	if c.Addition.PolicyAUD == "" {
		return fmt.Errorf("policy_aud is required")
	}
	c.stateCache = cache.New(5*time.Minute, 10*time.Minute)
	return nil
}

func (c *Cloudflare) Destroy() error {
	if c.stateCache != nil {
		c.stateCache.Flush()
	}
	return nil
}

var _ factory.IOidcProvider = (*Cloudflare)(nil)
