package accounts

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// pendingBinding 暂存 OAuth 绑定流程中的用户 UUID（review-2026-07-21 N7）。
// 原实现把 user.UUID 直接放入 Cookie 往返传输（未签名/加密），子域可伪造。
// 改为服务端短时暂存：Cookie 只存随机引用 token，UUID 不离开服务端。
type pendingBinding struct {
	userUUID  string
	expiresAt time.Time
}

var (
	pendingBindingMu    sync.Mutex
	pendingBindingStore = map[string]pendingBinding{}
)

const pendingBindingTTL = 10 * time.Minute

func pruneBindingExpiredLocked(now time.Time) {
	for k, v := range pendingBindingStore {
		if now.After(v.expiresAt) {
			delete(pendingBindingStore, k)
		}
	}
}

// StorePendingBinding 服务端短时暂存 OAuth 绑定流程的用户 UUID，返回一次性引用 token。
// 调用方应把 token 放入 Cookie（而非 UUID 本身），callback 时用 ConsumePendingBinding 取回 UUID。
func StorePendingBinding(userUUID string) (string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", err
	}
	token := hex.EncodeToString(tokenBytes)

	pendingBindingMu.Lock()
	defer pendingBindingMu.Unlock()
	now := time.Now()
	pruneBindingExpiredLocked(now)
	pendingBindingStore[token] = pendingBinding{
		userUUID:  userUUID,
		expiresAt: now.Add(pendingBindingTTL),
	}
	return token, nil
}

// ConsumePendingBinding 取出并删除某 token 对应的用户 UUID（一次性）；过期或不存在返回 ""。
func ConsumePendingBinding(token string) string {
	if token == "" {
		return ""
	}
	pendingBindingMu.Lock()
	defer pendingBindingMu.Unlock()
	now := time.Now()
	pruneBindingExpiredLocked(now)
	b, ok := pendingBindingStore[token]
	delete(pendingBindingStore, token)
	if !ok || now.After(b.expiresAt) {
		return ""
	}
	return b.userUUID
}

// ResetPendingBindingStoreForTests 重置存储（仅测试用）。
func ResetPendingBindingStoreForTests() {
	pendingBindingMu.Lock()
	defer pendingBindingMu.Unlock()
	pendingBindingStore = map[string]pendingBinding{}
}
