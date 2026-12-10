package public

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/oauth"
)

var initialAdminCredentialsPath = "./data/initial-admin-credentials.json"

type bindingStateLink struct {
	oauthState string
	expiresAt  time.Time
}

var (
	bindingStateMu    sync.Mutex
	bindingStateLinks = map[string]bindingStateLink{}
)

const (
	bindingStateTTL      = 10 * time.Minute
	maxBindingStateLinks = 2048
)

func linkBindingTokenToOAuthState(bindingToken, oauthState string) {
	if bindingToken == "" || oauthState == "" {
		return
	}
	now := time.Now()
	bindingStateMu.Lock()
	defer bindingStateMu.Unlock()
	for k, v := range bindingStateLinks {
		if now.After(v.expiresAt) {
			delete(bindingStateLinks, k)
		}
	}
	// review-2026-12-10: bound bindingStateLinks size by evicting the oldest entry.
	if _, exists := bindingStateLinks[bindingToken]; !exists && len(bindingStateLinks) >= maxBindingStateLinks {
		var oldestKey string
		var oldestExpiry time.Time
		first := true
		for k, v := range bindingStateLinks {
			if first || v.expiresAt.Before(oldestExpiry) {
				oldestKey = k
				oldestExpiry = v.expiresAt
				first = false
			}
		}
		if !first {
			delete(bindingStateLinks, oldestKey)
		}
	}
	bindingStateLinks[bindingToken] = bindingStateLink{
		oauthState: oauthState,
		expiresAt:  now.Add(bindingStateTTL),
	}
}

func consumeAndVerifyBindingState(bindingToken, oauthState string) bool {
	if bindingToken == "" || oauthState == "" {
		return false
	}
	now := time.Now()
	bindingStateMu.Lock()
	defer bindingStateMu.Unlock()
	for k, v := range bindingStateLinks {
		if now.After(v.expiresAt) {
			delete(bindingStateLinks, k)
		}
	}
	link, ok := bindingStateLinks[bindingToken]
	delete(bindingStateLinks, bindingToken)
	if !ok || now.After(link.expiresAt) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(link.oauthState), []byte(oauthState)) == 1
}

// /api/oauth
func OAuth(c *gin.Context) {
	// review-2026-11-30 P1-5: fail closed on config read errors.
	OAuthEnabled, err := config.GetAs[bool](config.OAuthEnabledKey, false)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to read OAuth configuration", err)
		return
	}
	if !OAuthEnabled {
		api.RespondError(c, http.StatusForbidden, "OAuth is not enabled")
		return
	}

	callbackURL := utils.GetCallbackURL(c)
	if callbackURL == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid request host")
		return
	}

	authURL, state := oauth.CurrentProvider().GetAuthorizationURL(callbackURL)

	// review-2026-11-30 P2-7: bind any active external-account binding token to the
	// exact oauth_state issued here so another flow's callback cannot hijack binding.
	if bindingToken, err := c.Cookie("binding_external_account"); err == nil && bindingToken != "" {
		linkBindingTokenToOAuthState(bindingToken, state)
	}

	utils.SetCookieSameSite(c, "oauth_state", state, 3600, "/", "", true, http.SameSiteLaxMode)

	c.Redirect(302, authURL)
}

// /api/oauth_callback
func OAuthCallback(c *gin.Context) {
	// review-2026-11-30 P1-5: fail-closed check on OAuthEnabledKey before touching state or provider.
	oauthEnabled, err := config.GetAs[bool](config.OAuthEnabledKey, false)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to read OAuth configuration", err)
		return
	}
	if !oauthEnabled {
		api.RespondError(c, http.StatusForbidden, "OAuth is not enabled")
		return
	}

	// 验证state防止CSRF攻击
	state, _ := c.Cookie("oauth_state")
	utils.SetCookieSameSite(c, "oauth_state", "", -1, "/", "", true, http.SameSiteLaxMode)

	// 获取当前OAuth提供商名称
	providerName := oauth.CurrentProvider().GetName()

	providersSkipStateCheck := []string{"qq"}
	if slices.Contains(providersSkipStateCheck, providerName) {
		// QQ 聚合登录平台不会在回调 query 中回传 state 参数，
		// 因此无法在此处做 cookie ↔ query 的匹配。
		// QQ provider 的 OnCallback 内部使用独立的 stateCache 做一次性验证（用后即删），
		// 这里仅检查 cookie 是否存在，确保用户经过了 /api/oauth 流程。
		if state == "" {
			api.RespondError(c, http.StatusBadRequest, "Invalid state")
			return
		}
	} else {
		// 对于其他提供商，严格验证 state 匹配（常量时间比较，避免时序侧信道，review-fix S-M2）。
		queryState := c.Query("state")
		if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(queryState)) != 1 {
			api.RespondError(c, http.StatusBadRequest, "Invalid state")
			return
		}
	}

	// Read and clear binding cookie before provider callback so failures never leave
	// a lingering binding token behind. review-2026-11-30 P2-7
	bindingToken, _ := c.Cookie("binding_external_account")
	if bindingToken != "" {
		utils.SetCookieSameSite(c, "binding_external_account", "", -1, "/", "", true, http.SameSiteStrictMode)
		if providerName == "qq" {
			_ = accounts.ConsumePendingBinding(bindingToken)
			consumeAndVerifyBindingState(bindingToken, state)
			api.RespondError(c, http.StatusForbidden, "External account binding is not supported for QQ OAuth")
			return
		}
		if !consumeAndVerifyBindingState(bindingToken, state) {
			_ = accounts.ConsumePendingBinding(bindingToken)
			api.RespondError(c, http.StatusBadRequest, "Invalid OAuth binding state")
			return
		}
	}

	callbackURL := utils.GetCallbackURL(c)
	if callbackURL == "" {
		if bindingToken != "" {
			_ = accounts.ConsumePendingBinding(bindingToken)
		}
		api.RespondError(c, http.StatusBadRequest, "Invalid request host")
		return
	}

	queries := make(map[string]string)
	for key, values := range c.Request.URL.Query() {
		if len(values) > 0 {
			queries[key] = values[0]
		}
	}
	oidcUser, err := oauth.CurrentProvider().OnCallback(c, state, queries, callbackURL)
	if err != nil {
		if bindingToken != "" {
			_ = accounts.ConsumePendingBinding(bindingToken)
		}
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to get user info", err)
		return
	}

	// review-2026-11-30 P1-5: defensively reject empty/whitespace provider user IDs.
	trimmedUserID := strings.TrimSpace(oidcUser.UserId)
	if trimmedUserID == "" {
		if bindingToken != "" {
			_ = accounts.ConsumePendingBinding(bindingToken)
		}
		api.RespondError(c, http.StatusBadRequest, "Invalid user info from OAuth provider")
		return
	}

	// ID作为SSO ID
	sso_id := fmt.Sprintf("%s_%s", providerName, trimmedUserID)

	// 如果cookie中有binding_external_account，说明是绑定外部账号
	// 否则是登录
	// Cookie 存的是服务端引用 token，需取出对应 user.UUID（review-2026-07-21 N7）
	uuid := accounts.ConsumePendingBinding(bindingToken)
	if uuid != "" {
		// 绑定外部账号
		session, _ := c.Cookie("session_token")
		user, err := accounts.GetUserBySession(session)
		if err != nil || user.UUID != uuid {
			api.RespondError(c, http.StatusInternalServerError, "Binding failed")
			return
		}
		err = accounts.BindingExternalAccount(user.UUID, sso_id)
		if err != nil {
			api.RespondError(c, http.StatusInternalServerError, "Binding failed")
			return
		}
		auditlog.Log(c.ClientIP(), user.UUID, "bound external account (OAuth)"+fmt.Sprintf(",sso_id: %s", sso_id), "login")
		c.Redirect(302, "/admin")
		return
	}

	// 尝试获取用户
	user, err := accounts.GetUserBySSO(sso_id)
	if err != nil {
		api.RespondError(c, http.StatusUnauthorized, "please log in and bind your external account first.")
		return
	}

	// 开了 2FA 就必须过第二因素，OAuth 也不例外。
	//
	// 原实现在这里直接签发 30 天 admin 会话，从未读过 user.TwoFactor：管理员配了
	// TOTP、/api/me 也在回报 2fa_enabled=true，但攻破那个 GitHub 账号即可完整绕过。
	// 这里改成先落一个 5 分钟的"待验证"状态（Cookie 只带随机引用 token，UUID 不出
	// 服务端），再由 POST /api/oauth/2fa 校验 TOTP 后才发会话。
	// review-2026-07-26 P1-3
	if user.TwoFactor != "" {
		pendingToken, err := accounts.StorePendingOAuth2FA(user.UUID)
		if err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
			return
		}
		utils.SetCookieSameSite(c, accounts.PendingOAuth2FACookie, pendingToken,
			accounts.PendingOAuth2FACookieMaxAge, "/", "", true, http.SameSiteStrictMode)
		auditlog.Log(c.ClientIP(), user.UUID, "OAuth login pending 2FA verification", "auth")
		// 跳 /admin 而不是 /login：SPA 里**没有** /login 路由（routes.tsx 的通配
		// 分支会把它渲染成 404 页），而 /admin 在未登录时正好渲染 LoginCard，
		// LoginCard 挂载后会探测待验证状态并显示验证码输入框。
		c.Redirect(302, "/admin?oauth_2fa=1")
		return
	}

	// 创建会话
	session, err := accounts.CreateSession(user.UUID, 2592000, c.Request.UserAgent(), c.ClientIP(), "oauth")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	// 设置cookie并返回
	utils.SetCookieSameSite(c, "session_token", session, 2592000, "/", "", true, http.SameSiteStrictMode)
	if err := api.RotateCSRFCookie(c); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "failed to initialize csrf token")
		return
	}
	// review-2026-11-30 P2-7: remove plaintext bootstrap credentials after successful OAuth login.
	_ = os.Remove(initialAdminCredentialsPath)
	auditlog.Log(c.ClientIP(), user.UUID, "logged in (OAuth)", "login")
	c.Redirect(302, "/admin")
}
