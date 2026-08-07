package accounts

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// pendingOAuth2FA 暂存"OAuth 已认证、但还欠一个 TOTP 码"的用户（review-2026-07-26 P1-3）。
//
// 背景：OAuthCallback 原本在 GetUserBySSO 成功后直接签发 30 天的 admin 会话，
// 全程没有读过 user.TwoFactor。也就是说管理员开了 2FA、面板也在 /api/me 里回报
// "2fa_enabled": true，但只要攻破那个 GitHub 账号就能完全绕过第二因素——
// 而"能绕过"恰恰是第二因素存在的意义。
//
// 与 pendingBinding 同样的形态：服务端短时暂存，Cookie 里只放随机引用 token，
// 用户 UUID 不离开服务端。TTL 取 5 分钟——足够输一个 TOTP 码，又不至于让一个
// "半程认证"状态长期挂着。
type pendingOAuth2FA struct {
	userUUID  string
	expiresAt time.Time
}

var (
	pendingOAuth2FAMu    sync.Mutex
	pendingOAuth2FAStore = map[string]pendingOAuth2FA{}
)

const (
	pendingOAuth2FATTL = 5 * time.Minute
	// PendingOAuth2FACookie 是承载引用 token 的 Cookie 名。
	PendingOAuth2FACookie = "oauth_2fa_token"
	// PendingOAuth2FACookieMaxAge 与 TTL 保持一致（秒）。
	PendingOAuth2FACookieMaxAge = int(pendingOAuth2FATTL / time.Second)
)

func prunePendingOAuth2FALocked(now time.Time) {
	for k, v := range pendingOAuth2FAStore {
		if now.After(v.expiresAt) {
			delete(pendingOAuth2FAStore, k)
		}
	}
}

// StorePendingOAuth2FA 暂存待验证 2FA 的用户 UUID，返回一次性引用 token。
func StorePendingOAuth2FA(userUUID string) (string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", err
	}
	token := hex.EncodeToString(tokenBytes)

	pendingOAuth2FAMu.Lock()
	defer pendingOAuth2FAMu.Unlock()
	now := time.Now()
	prunePendingOAuth2FALocked(now)
	pendingOAuth2FAStore[token] = pendingOAuth2FA{
		userUUID:  userUUID,
		expiresAt: now.Add(pendingOAuth2FATTL),
	}
	return token, nil
}

// PeekPendingOAuth2FA 查看 token 对应的用户 UUID，但**不**消费它。
//
// 验证码可能输错，输错不该让用户重走一遍整个 OAuth 流程；只有验证成功
// （或显式放弃）才调 ConsumePendingOAuth2FA。过期或不存在返回 ""。
func PeekPendingOAuth2FA(token string) string {
	if token == "" {
		return ""
	}
	pendingOAuth2FAMu.Lock()
	defer pendingOAuth2FAMu.Unlock()
	now := time.Now()
	prunePendingOAuth2FALocked(now)
	p, ok := pendingOAuth2FAStore[token]
	if !ok || now.After(p.expiresAt) {
		return ""
	}
	return p.userUUID
}

// ConsumePendingOAuth2FA 取出并删除 token 对应的用户 UUID（一次性）。
func ConsumePendingOAuth2FA(token string) string {
	if token == "" {
		return ""
	}
	pendingOAuth2FAMu.Lock()
	defer pendingOAuth2FAMu.Unlock()
	now := time.Now()
	prunePendingOAuth2FALocked(now)
	p, ok := pendingOAuth2FAStore[token]
	delete(pendingOAuth2FAStore, token)
	if !ok || now.After(p.expiresAt) {
		return ""
	}
	return p.userUUID
}

// ResetPendingOAuth2FAStoreForTests 重置存储（仅测试用）。
func ResetPendingOAuth2FAStoreForTests() {
	pendingOAuth2FAMu.Lock()
	defer pendingOAuth2FAMu.Unlock()
	pendingOAuth2FAStore = map[string]pendingOAuth2FA{}
}
