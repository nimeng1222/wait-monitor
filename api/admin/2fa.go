package admin

import (
	"image/png"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
)

func Generate2FA(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	secret, img, err := accounts.Generate2Fa()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to generate 2FA", err)
		return
	}
	// secret 暂存服务端而非 Cookie（review-fix S-M4），避免明文信道截获。
	accounts.StorePending2FASecret(requesterUUID, secret)
	c.Header("Content-Type", "image/png")
	c.Writer.WriteHeader(200)
	png.Encode(c.Writer, img)
}

func Enable2FA(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "2FA secret or code not provided")
		return
	}
	// secret 从服务端一次性暂存取出（review-fix S-M4），不再经 Cookie 往返。
	secret := accounts.ConsumePending2FASecret(requesterUUID)
	code := req.Code
	if secret == "" || code == "" {
		api.RespondError(c, 400, "2FA secret expired or code not provided")
		return
	}
	if !totp.Validate(code, secret) {
		// 校验失败把 secret 放回，允许用户用同一 QR 在 TTL 内重试。
		accounts.StorePending2FASecret(requesterUUID, secret)
		api.RespondError(c, 400, "Invalid 2FA code")
		return
	}
	if err := accounts.Enable2Fa(requesterUUID, secret); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to enable 2FA", err)
		return
	}
	api.RespondSuccess(c, "2FA enabled successfully")
}

func Disable2FA(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	err := accounts.Disable2Fa(requesterUUID)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to disable 2FA", err)
		return
	}
	api.RespondSuccess(c, "")
}
