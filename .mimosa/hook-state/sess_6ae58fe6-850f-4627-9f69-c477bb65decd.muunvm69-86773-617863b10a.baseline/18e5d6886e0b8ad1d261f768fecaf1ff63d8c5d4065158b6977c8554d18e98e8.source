package admin

import (
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/ratelimit"
)

// twoFactorAttemptLimiter 限制 2FA 验证码的尝试频率。
//
// Disable2FA / Enable2FA 的换绑分支都会做 TOTP 比对，而 admin 路由组上没有任何
// 限流。TOTP 只有 6 位（10^6），且 totp.Validate 默认 Skew=1 会同时接受相邻时间步 ——
// 不限速的话，一个被窃的会话可以直接把验证码爆出来，那道刚加上的"关闭 2FA 需要
// 验证码"的门就等于没有。这里按 IP 做滑动窗口 + 指数退避，与公开端点同一套实现。
// review-2026-07-26 复审
var twoFactorAttemptLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(10),
	ratelimit.WithWindow(time.Minute),
)

// 可测试接缝（同 client.go 的 adminListClientBasicInfo 约定）：
// 测试替换后用 t.Cleanup/defer 还原。
var adminGetUserByUUID = accounts.GetUserByUUID

// guard2FAAttempt 在做任何 TOTP 比对之前检查限流；被限流时直接写回 429。
func guard2FAAttempt(c *gin.Context, requesterUUID, action string) bool {
	allowed, retryAfter := twoFactorAttemptLimiter.Allow(c.ClientIP())
	if allowed {
		return true
	}
	c.Header("Retry-After", strconv.Itoa(max(1, int(retryAfter.Round(time.Second).Seconds()))))
	auditlog.Log(c.ClientIP(), requesterUUID, "2FA attempts rate limited ("+action+")", "auth")
	api.RespondError(c, http.StatusTooManyRequests, "Too many 2FA attempts, please retry later")
	return false
}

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
		// CurrentCode 仅在"已启用 2FA 又要换绑"时需要。
		CurrentCode string `json:"current_2fa_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "2FA secret or code not provided")
		return
	}
	// 已经启用 2FA 的账号要换绑，必须先出示当前有效的验证码。
	//
	// 否则 Disable2FA 的加固形同虚设：拿着被窃会话的攻击者不去"关闭"第二因素，
	// 而是 generate 一个自己的新 secret 再 enable —— Enable2Fa 是一条无条件的
	// UPDATE two_factor=<新 secret>，受害者的验证器当场失效，第二因素落到攻击者手里，
	// 比直接关掉对攻击者更有利。review-2026-07-26 复审
	//
	// 查询出错必须 fail-closed：原写法 `err == nil && user.TwoFactor != ""` 会在
	// 数据库抖动时静默跳过换绑检查直接放行，等于给上面这道门留了一条旁路。
	user, err := adminGetUserByUUID(requesterUUID)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to query user", err)
		return
	}
	if user.TwoFactor != "" {
		current := strings.TrimSpace(req.CurrentCode)
		if current == "" {
			api.RespondError(c, http.StatusBadRequest,
				"Two-factor authentication is already enabled; provide a current code to replace it")
			return
		}
		if !guard2FAAttempt(c, requesterUUID, "re-enroll") {
			return
		}
		if ok, verifyErr := accounts.Verify2Fa(requesterUUID, current); verifyErr != nil || !ok {
			auditlog.Log(c.ClientIP(), requesterUUID, "failed 2FA re-enrollment attempt (invalid current code)", "auth")
			api.RespondError(c, http.StatusForbidden, "Invalid current 2FA code")
			return
		}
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
	auditlog.Log(c.ClientIP(), requesterUUID, "two-factor authentication enabled", "warn")
	api.RespondSuccess(c, "2FA enabled successfully")
}

// Disable2FA 关闭两步验证，要求出示一个当前有效的 TOTP 码。
//
// 原实现只看会话是否有效就直接关掉 —— 也就是说任何一个被窃取的会话 cookie
// （XSS、借用的浏览器、泄露的备份）都能把账号的第二因素摘掉，而第二因素存在的
// 意义正是"光有会话还不够"。启用 2FA 时都要求验证码，关闭时更应该要求。
// review-2026-07-26 P2
func Disable2FA(c *gin.Context) {
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}

	var req struct {
		Code string `json:"2fa_code"`
	}
	// 绑定失败按"没提供验证码"处理，下面统一给 400。
	_ = c.ShouldBindJSON(&req)
	if strings.TrimSpace(req.Code) == "" {
		api.RespondError(c, http.StatusBadRequest, "2FA code is required to disable two-factor authentication")
		return
	}
	if !guard2FAAttempt(c, requesterUUID, "disable") {
		return
	}
	if ok, verifyErr := accounts.Verify2Fa(requesterUUID, strings.TrimSpace(req.Code)); verifyErr != nil || !ok {
		auditlog.Log(c.ClientIP(), requesterUUID, "failed 2FA disable attempt (invalid code)", "auth")
		api.RespondError(c, http.StatusForbidden, "Invalid 2FA code")
		return
	}

	err := accounts.Disable2Fa(requesterUUID)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to disable 2FA", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "two-factor authentication disabled", "warn")
	api.RespondSuccess(c, "")
}
