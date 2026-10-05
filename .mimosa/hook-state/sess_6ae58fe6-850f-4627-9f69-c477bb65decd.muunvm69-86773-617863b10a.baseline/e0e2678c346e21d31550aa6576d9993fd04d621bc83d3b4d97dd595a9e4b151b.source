package accounts

import (
	"testing"
)

// review-2026-07-26 P1-3：OAuth 登录过去直接签发 30 天 admin 会话，
// 从不读 user.TwoFactor —— 攻破外部账号即可完整绕过第二因素。
// 现在回调只落一个短时"待验证"状态，会话要等 TOTP 校验通过才发。

func TestPendingOAuth2FARoundTrip(t *testing.T) {
	ResetPendingOAuth2FAStoreForTests()

	token, err := StorePendingOAuth2FA("user-uuid-1")
	if err != nil {
		t.Fatalf("StorePendingOAuth2FA: %v", err)
	}
	if token == "" {
		t.Fatal("expected a non-empty reference token")
	}
	// 引用 token 必须足够长：它是 Cookie 里唯一的凭据。
	if len(token) < 32 {
		t.Errorf("reference token is only %d chars; want a high-entropy value", len(token))
	}

	// Peek 不消费：验证码输错不该逼用户重走整个 OAuth 流程。
	if got := PeekPendingOAuth2FA(token); got != "user-uuid-1" {
		t.Fatalf("PeekPendingOAuth2FA = %q, want user-uuid-1", got)
	}
	if got := PeekPendingOAuth2FA(token); got != "user-uuid-1" {
		t.Fatalf("Peek must not consume the entry; second call = %q", got)
	}

	// Consume 一次性。
	if got := ConsumePendingOAuth2FA(token); got != "user-uuid-1" {
		t.Fatalf("ConsumePendingOAuth2FA = %q, want user-uuid-1", got)
	}
	if got := ConsumePendingOAuth2FA(token); got != "" {
		t.Fatalf("token must be single-use; second consume returned %q", got)
	}
	if got := PeekPendingOAuth2FA(token); got != "" {
		t.Fatalf("consumed token must no longer peek; got %q", got)
	}
}

func TestPendingOAuth2FARejectsUnknownToken(t *testing.T) {
	ResetPendingOAuth2FAStoreForTests()

	for _, token := range []string{"", "nope", "deadbeef"} {
		if got := PeekPendingOAuth2FA(token); got != "" {
			t.Errorf("PeekPendingOAuth2FA(%q) = %q, want empty", token, got)
		}
		if got := ConsumePendingOAuth2FA(token); got != "" {
			t.Errorf("ConsumePendingOAuth2FA(%q) = %q, want empty", token, got)
		}
	}
}

// 每次调用都必须产生互不相同的引用 token。
func TestPendingOAuth2FATokensAreUnique(t *testing.T) {
	ResetPendingOAuth2FAStoreForTests()

	seen := map[string]struct{}{}
	for i := 0; i < 128; i++ {
		token, err := StorePendingOAuth2FA("user")
		if err != nil {
			t.Fatalf("StorePendingOAuth2FA: %v", err)
		}
		if _, dup := seen[token]; dup {
			t.Fatalf("duplicate reference token generated: %q", token)
		}
		seen[token] = struct{}{}
	}
}

// Cookie 里放的必须是引用 token，而不是用户 UUID —— 与 pendingBinding 同样的约定。
func TestPendingOAuth2FACookieCarriesOnlyAReference(t *testing.T) {
	ResetPendingOAuth2FAStoreForTests()

	const uuid = "11111111-2222-3333-4444-555555555555"
	token, err := StorePendingOAuth2FA(uuid)
	if err != nil {
		t.Fatalf("StorePendingOAuth2FA: %v", err)
	}
	if token == uuid {
		t.Fatal("the cookie value must not be the user UUID itself")
	}
	if PendingOAuth2FACookie == "" {
		t.Error("PendingOAuth2FACookie must be named")
	}
	// TTL 要短：这是一个"半程认证"状态。
	if PendingOAuth2FACookieMaxAge <= 0 || PendingOAuth2FACookieMaxAge > 600 {
		t.Errorf("PendingOAuth2FACookieMaxAge = %d seconds; want a short-lived window", PendingOAuth2FACookieMaxAge)
	}
}
