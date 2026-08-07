package admin

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/oauth"
	"github.com/wait/wait/utils/oauth/factory"
)

func BindingExternalAccount(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	user, err := accounts.GetUserBySession(session)
	if err != nil {
		api.RespondErrorInternal(c, 500, "No user found", err)
		return
	}

	// 服务端暂存 user.UUID，Cookie 只存随机引用 token（review-2026-07-21 N7）。
	// 原实现把 user.UUID 直接放 Cookie（未签名），子域可伪造；改为服务端存储更安全。
	bindingToken, err := accounts.StorePendingBinding(user.UUID)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to initiate binding", err)
		return
	}
	utils.SetCookieSameSite(c, "binding_external_account", bindingToken, 3600, "/", "", true, http.SameSiteLaxMode)

	// POST 请求返回 JSON，由前端执行跳转；兼容 GET 请求直接重定向
	if c.Request.Method == http.MethodPost {
		api.RespondSuccess(c, gin.H{"redirect": "/api/oauth"})
		return
	}
	c.Redirect(302, "/api/oauth")
}
func UnbindExternalAccount(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	user, err := accounts.GetUserBySession(session)
	if err != nil {
		api.RespondErrorInternal(c, 500, "No user found", err)
		return
	}

	err = accounts.UnbindExternalAccountSafely(user.UUID)
	if errors.Is(err, accounts.ErrLastSSOBinding) {
		api.RespondError(c, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to unbind external account", err)
		return
	}

	api.RespondSuccess(c, nil)
}

func GetOidcProvider(c *gin.Context) {
	provider := c.Query("provider")
	if provider != "" {
		// 如果指定了provider，返回单个提供者的配置
		config, err := database.GetOidcConfigByName(provider)
		if err != nil {
			api.RespondErrorInternal(c, 404, "Provider not found", err)
			return
		}
		api.RespondSuccess(c, config)
		return
	}
	// 否则返回所有提供者的配置
	providers := factory.GetProviderConfigs()
	if len(providers) == 0 {
		api.RespondError(c, 404, "No OIDC providers found")
		return
	}
	api.RespondSuccess(c, providers)
}

func SetOidcProvider(c *gin.Context) {
	var oidcConfig models.OidcProvider
	if err := c.ShouldBindJSON(&oidcConfig); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid configuration", err)
		return
	}
	if oidcConfig.Name == "" {
		api.RespondError(c, 400, "Provider name is required")
		return
	}
	_, exists := factory.GetConstructor(oidcConfig.Name)
	if !exists {
		api.RespondError(c, 404, "Provider not found: "+oidcConfig.Name)
		return
	}

	if err := database.SaveOidcConfig(&oidcConfig); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to save OIDC provider configuration", err)
		return
	}
	OAuthProvider, _ := config.GetAs[string](config.OAuthProviderKey, "github")
	// 正在使用，重载
	if OAuthProvider == oidcConfig.Name {
		err := oauth.LoadProvider(oidcConfig.Name, oidcConfig.Addition)
		if err != nil {
			api.RespondErrorInternal(c, 500, "Failed to load OIDC provider", err)
			return
		}
	}
	api.RespondSuccess(c, gin.H{"message": "OIDC provider set successfully"})
}
