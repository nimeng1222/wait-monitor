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
	"gorm.io/gorm"
)

func BindingExternalAccount(c *gin.Context) {
	// review-2026-11-30 P2-7: QQ aggregation login omits state in callbacks, making
	// account-binding CSRF impossible to prevent at the protocol layer.
	if oauth.CurrentProvider() != nil && oauth.CurrentProvider().GetName() == "qq" {
		api.RespondError(c, http.StatusForbidden, "External account binding is not supported for QQ OAuth")
		return
	}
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
		// IdP 凭据不回显到浏览器：敏感字段以 __masked__ 返回，
		// 保存时由 SetOidcProvider 合并回旧值。review-2026-10-25 N06
		config.Addition = database.MaskOidcAddition(config.Addition)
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

	// GET 返回的是掩码后的配置；这里把 __masked__ 占位与库中旧值合并，
	// 避免"打开设置页→不改凭据直接保存"把 client_secret 清空。
	// review-2026-10-25 N06 / review-2026-11-30 P1-7: fail closed on decrypt/DB errors
	// so existing credentials cannot be overwritten, and still strip "__masked__"
	// when creating a brand-new provider row.
	existingAddition := "{}"
	existing, err := database.GetOidcConfigByName(oidcConfig.Name)
	if err == nil {
		existingAddition = existing.Addition
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load existing OIDC provider configuration", err)
		return
	}
	oidcConfig.Addition = database.MergeMaskedOidcAddition(oidcConfig.Addition, existingAddition)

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
