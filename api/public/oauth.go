package public

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/oauth"
)

// /api/oauth
func OAuth(c *gin.Context) {
	OAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !OAuthEnabled {
		api.RespondError(c, http.StatusForbidden, "OAuth is not enabled")
		return
	}

	authURL, state := oauth.CurrentProvider().GetAuthorizationURL(utils.GetCallbackURL(c))

	utils.SetCookieSameSite(c, "oauth_state", state, 3600, "/", "", true, http.SameSiteLaxMode)

	c.Redirect(302, authURL)
}

// /api/oauth_callback
func OAuthCallback(c *gin.Context) {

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

	queries := make(map[string]string)
	for key, values := range c.Request.URL.Query() {
		if len(values) > 0 {
			queries[key] = values[0]
		}
	}
	oidcUser, err := oauth.CurrentProvider().OnCallback(c, state, queries, utils.GetCallbackURL(c))
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to get user info", err)
		return
	}

	// ID作为SSO ID
	sso_id := fmt.Sprintf("%s_%s", oauth.CurrentProvider().GetName(), oidcUser.UserId)

	// 如果cookie中有binding_external_account，说明是绑定外部账号
	// 否则是登录
	// Cookie 存的是服务端引用 token，需取出对应 user.UUID（review-2026-07-21 N7）
	bindingToken, _ := c.Cookie("binding_external_account")
	utils.SetCookieSameSite(c, "binding_external_account", "", -1, "/", "", true, http.SameSiteStrictMode)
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
	if err := api.EnsureCSRFCookie(c); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "failed to initialize csrf token")
		return
	}
	auditlog.Log(c.ClientIP(), user.UUID, "logged in (OAuth)", "login")
	c.Redirect(302, "/admin")
}
