package public

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils"
)

// OAuth2FAStatus 告诉前端"当前是否有一个待验证 2FA 的 OAuth 登录在等着"。
//
// 前端在 /admin?oauth_2fa=1 落地后调用它（见 oauth.go 的 c.Redirect），从而知道
// 该不该显示验证码输入框，
// 而不必自己解析任何服务端状态。
func OAuth2FAStatus(c *gin.Context) {
	token, _ := c.Cookie(accounts.PendingOAuth2FACookie)
	api.RespondSuccess(c, gin.H{"pending": accounts.PeekPendingOAuth2FA(token) != ""})
}

// OAuth2FAVerify 校验 OAuth 登录的第二因素，通过后才真正签发会话。
//
// review-2026-07-26 P1-3：OAuthCallback 过去在这一步之前就把会话发掉了，
// 等于给开了 2FA 的账号留了一条完全绕过第二因素的路径。
func OAuth2FAVerify(c *gin.Context) {
	pendingToken, _ := c.Cookie(accounts.PendingOAuth2FACookie)
	uuid := accounts.PeekPendingOAuth2FA(pendingToken)
	if uuid == "" {
		api.RespondError(c, http.StatusUnauthorized, "No pending OAuth login; please sign in again")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	var data struct {
		TwoFa string `json:"2fa_code"`
	}
	if err := json.Unmarshal(bodyBytes, &data); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	if data.TwoFa == "" {
		api.RespondError(c, http.StatusBadRequest, "2FA code is required")
		return
	}

	// 复用密码登录那套按 IP + 账号的指数退避节流：否则这个端点就成了一个
	// 不限速的 TOTP 爆破入口（6 位码空间只有 10^6）。
	now := time.Now()
	throttleKey := "oauth2fa:" + uuid
	reservation, retryAfter := reserveLoginAttempt(c.ClientIP(), throttleKey, now)
	if reservation == nil {
		c.Header("Retry-After", strconv.Itoa(loginRetryAfterSeconds(retryAfter)))
		auditlog.Log(c.ClientIP(), uuid, "OAuth 2FA rate limited", "auth")
		api.RespondError(c, http.StatusTooManyRequests, "Too many attempts, please retry later")
		return
	}
	outcome := loginAttemptCanceled
	defer func() { completeLoginAttempt(reservation, outcome, time.Now()) }()

	if ok, err := accounts.Verify2Fa(uuid, data.TwoFa); err != nil || !ok {
		outcome = loginAttemptFailed
		auditlog.Log(c.ClientIP(), uuid, "failed OAuth 2FA verification", "auth")
		api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
		return
	}

	// 验证通过才消费待验证状态。
	if accounts.ConsumePendingOAuth2FA(pendingToken) == "" {
		api.RespondError(c, http.StatusUnauthorized, "No pending OAuth login; please sign in again")
		return
	}
	clearPendingOAuth2FACookie(c)

	session, err := accounts.CreateSession(uuid, 2592000, c.Request.UserAgent(), c.ClientIP(), "oauth")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create session", err)
		return
	}
	utils.SetCookieSameSite(c, "session_token", session, 2592000, "/", "", true, http.SameSiteStrictMode)
	if err := api.RotateCSRFCookie(c); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to initialize CSRF token")
		return
	}
	// review-2026-12-10: remove plaintext bootstrap credentials after successful OAuth 2FA login.
	_ = os.Remove(initialAdminCredentialsPath)
	outcome = loginAttemptSucceeded
	auditlog.Log(c.ClientIP(), uuid, "logged in (OAuth + 2FA)", "login")
	api.RespondSuccess(c, nil)
}

// OAuth2FACancel 放弃当前待验证的 OAuth 登录。
func OAuth2FACancel(c *gin.Context) {
	pendingToken, _ := c.Cookie(accounts.PendingOAuth2FACookie)
	accounts.ConsumePendingOAuth2FA(pendingToken)
	clearPendingOAuth2FACookie(c)
	api.RespondSuccess(c, nil)
}

func clearPendingOAuth2FACookie(c *gin.Context) {
	utils.SetCookieSameSite(c, accounts.PendingOAuth2FACookie, "", -1, "/", "", true, http.SameSiteStrictMode)
}
