package accounts

import (
	"testing"
	"time"
)

// TestPendingBindingStoreAndConsume 验证 OAuth 绑定服务端存储（review-2026-07-21 N7）
func TestPendingBindingStoreAndConsume(t *testing.T) {
	ResetPendingBindingStoreForTests()

	// 存储
	token, err := StorePendingBinding("user-uuid-123")
	if err != nil {
		t.Fatalf("StorePendingBinding failed: %v", err)
	}
	if token == "" {
		t.Fatal("token should not be empty")
	}

	// 消费：应返回正确的 UUID
	uuid := ConsumePendingBinding(token)
	if uuid != "user-uuid-123" {
		t.Fatalf("expected user-uuid-123, got %q", uuid)
	}

	// 二次消费：应返回空（一次性）
	uuid2 := ConsumePendingBinding(token)
	if uuid2 != "" {
		t.Fatalf("second consume should return empty, got %q", uuid2)
	}
}

func TestPendingBindingEmptyToken(t *testing.T) {
	if uuid := ConsumePendingBinding(""); uuid != "" {
		t.Fatalf("empty token should return empty, got %q", uuid)
	}
}

func TestPendingBindingUnknownToken(t *testing.T) {
	ResetPendingBindingStoreForTests()
	if uuid := ConsumePendingBinding("nonexistent-token"); uuid != "" {
		t.Fatalf("unknown token should return empty, got %q", uuid)
	}
}

func TestPendingBindingDifferentTokensForDifferentUsers(t *testing.T) {
	ResetPendingBindingStoreForTests()

	token1, _ := StorePendingBinding("user-A")
	token2, _ := StorePendingBinding("user-B")

	if token1 == token2 {
		t.Fatal("different users should get different tokens")
	}

	if ConsumePendingBinding(token1) != "user-A" {
		t.Fatal("token1 should map to user-A")
	}
	if ConsumePendingBinding(token2) != "user-B" {
		t.Fatal("token2 should map to user-B")
	}
}

func TestPendingBindingExpiry(t *testing.T) {
	ResetPendingBindingStoreForTests()

	// 直接注入过期状态
	pendingBindingMu.Lock()
	pendingBindingStore["expired-token"] = pendingBinding{
		userUUID:  "expired-user",
		expiresAt: time.Now().Add(-1 * time.Minute),
	}
	pendingBindingMu.Unlock()

	if uuid := ConsumePendingBinding("expired-token"); uuid != "" {
		t.Fatalf("expired token should return empty, got %q", uuid)
	}
}
