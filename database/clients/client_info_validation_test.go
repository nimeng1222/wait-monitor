package clients

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

func TestValidateClientBasicInfoUpdateRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name   string
		update map[string]interface{}
	}{
		{
			name: "missing cpu_cores",
			update: map[string]interface{}{
				"mem_total":  float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "invalid cpu_cores type",
			update: map[string]interface{}{
				"cpu_cores":  "4",
				"mem_total":  float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "negative mem_total",
			update: map[string]interface{}{
				"cpu_cores":  float64(4),
				"mem_total":  float64(-1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "too large swap_total",
			update: map[string]interface{}{
				"cpu_cores":  float64(4),
				"mem_total":  float64(1),
				"swap_total": 1e30,
				"disk_total": float64(1),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateClientBasicInfoUpdate(tc.update); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
}

func TestTokenLookupCannotRefillCacheAfterRotation(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientID, oldToken, err := CreateClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DeleteClient(clientID) })
	arrived, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	const callback = "security_token_rotation_barrier"
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*models.Client); ok && row.UUID == clientID {
			once.Do(func() { close(arrived); <-resume })
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(callback) })
	finished := make(chan error, 1)
	go func() { _, err := GetClientUUIDByToken(oldToken); finished <- err }()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("lookup barrier not reached")
	}
	newToken, err := ResetClientToken(clientID)
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil {
		t.Fatal("in-flight lookup authenticated after token rotation")
	}
	if _, ok := getCachedClientUUIDByToken(oldToken); ok {
		t.Fatal("old lookup refilled positive cache after revocation")
	}
	if _, err := GetClientUUIDByToken(oldToken); err == nil {
		t.Fatal("old token remains valid")
	}
	if got, err := GetClientUUIDByToken(newToken); err != nil || got != clientID {
		t.Fatalf("new credential rejected: %v", err)
	}
}

func TestDeleteClientInvalidatesAuthenticationCache(t *testing.T) {
	id, token, err := CreateClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GetClientUUIDByToken(token); err != nil {
		t.Fatal(err)
	}
	if err := DeleteClient(id); err != nil {
		t.Fatal(err)
	}
	if _, err := GetClientUUIDByToken(token); err == nil {
		t.Fatal("deleted node's credential still authenticates")
	}
}

func TestGetClientUUIDByTokenUsesTTLCache(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientUUID := uuid.NewString()
	token := fmt.Sprintf("cache-token-%d", time.Now().UnixNano())

	createTestClientRecord(t, models.Client{
		UUID:  clientUUID,
		Token: token,
	})

	resolvedUUID, err := GetClientUUIDByToken(token)
	if err != nil {
		t.Fatalf("failed to resolve token first time: %v", err)
	}
	if resolvedUUID != clientUUID {
		t.Fatalf("expected uuid %s, got %s", clientUUID, resolvedUUID)
	}

	if err := db.Delete(&models.Client{}, "uuid = ?", clientUUID).Error; err != nil {
		t.Fatalf("failed to delete client directly from db: %v", err)
	}

	resolvedUUID, err = GetClientUUIDByToken(token)
	if err != nil {
		t.Fatalf("expected cached uuid before ttl expiry, got error: %v", err)
	}
	if resolvedUUID != clientUUID {
		t.Fatalf("expected cached uuid %s, got %s", clientUUID, resolvedUUID)
	}

	time.Sleep(clientTokenCacheTTL + 100*time.Millisecond)

	if _, err := GetClientUUIDByToken(token); err == nil {
		t.Fatal("expected lookup error after ttl expiry and backing record deletion")
	}
}

func TestEditClientTokenInvalidatesTokenCache(t *testing.T) {
	clientUUID := uuid.NewString()
	oldToken := fmt.Sprintf("old-token-%d", time.Now().UnixNano())
	newToken := fmt.Sprintf("new-token-%d", time.Now().UnixNano())

	createTestClientRecord(t, models.Client{
		UUID:  clientUUID,
		Token: oldToken,
	})

	if _, err := GetClientUUIDByToken(oldToken); err != nil {
		t.Fatalf("failed to prime old token cache: %v", err)
	}

	if err := EditClientToken(clientUUID, newToken); err != nil {
		t.Fatalf("failed to edit client token: %v", err)
	}

	if _, err := GetClientUUIDByToken(oldToken); err == nil {
		t.Fatal("expected old token lookup to fail after token update")
	}

	resolvedUUID, err := GetClientUUIDByToken(newToken)
	if err != nil {
		t.Fatalf("failed to resolve new token: %v", err)
	}
	if resolvedUUID != clientUUID {
		t.Fatalf("expected uuid %s for new token, got %s", clientUUID, resolvedUUID)
	}
}

func TestSaveClientTokenUpdateInvalidatesTokenCache(t *testing.T) {
	clientUUID := uuid.NewString()
	oldToken := fmt.Sprintf("save-old-token-%d", time.Now().UnixNano())
	newToken := fmt.Sprintf("save-new-token-%d", time.Now().UnixNano())

	createTestClientRecord(t, models.Client{
		UUID:  clientUUID,
		Token: oldToken,
	})

	if _, err := GetClientUUIDByToken(oldToken); err != nil {
		t.Fatalf("failed to prime old token cache: %v", err)
	}

	if err := SaveClient(map[string]interface{}{
		"uuid":  clientUUID,
		"token": newToken,
	}); err != nil {
		t.Fatalf("failed to save client token update: %v", err)
	}

	if _, err := GetClientUUIDByToken(oldToken); err == nil {
		t.Fatal("expected old token lookup to fail after SaveClient token update")
	}

	resolvedUUID, err := GetClientUUIDByToken(newToken)
	if err != nil {
		t.Fatalf("failed to resolve new token after SaveClient: %v", err)
	}
	if resolvedUUID != clientUUID {
		t.Fatalf("expected uuid %s for new token, got %s", clientUUID, resolvedUUID)
	}
}

// TestApplyClientInfoWhitelistStripsManagementFields 验证 mass-assignment 防护：
// agent 上报中的 token/hidden/weight/price/group/tags 等管理字段必须被白名单过滤掉，
// 只保留硬件/系统/网络等可写信息字段（audit-H1）。
func TestApplyClientInfoWhitelistStripsManagementFields(t *testing.T) {
	update := map[string]interface{}{
		"uuid":          "client-1", // 非 agent 可写（由 handler 注入）
		"token":         "attacker-controlled-token",
		"hidden":        true,
		"weight":        999,
		"price":         0.01,
		"group":         "trusted",
		"tags":          "admin",
		"remark":        "injected",
		"billing_cycle": 12,
		"traffic_limit": int64(1 << 30),
		"name":          "my-node",
		"cpu_name":      "Intel i7",
		"arch":          "amd64",
		"cpu_cores":     int(8),
		"os":            "Ubuntu 24.04",
		"ipv4":          "10.0.0.1",
		"mem_total":     int64(17179869184),
		"version":       "0.0.1",
	}

	filtered := applyClientInfoWhitelist(update)

	// 危险字段必须被剔除
	for _, forbidden := range []string{"token", "hidden", "weight", "price", "group", "tags", "remark", "uuid", "billing_cycle", "traffic_limit"} {
		if _, present := filtered[forbidden]; present {
			t.Fatalf("forbidden field %q leaked through whitelist: %#v", forbidden, filtered)
		}
	}

	// 合法信息字段必须保留
	for _, allowed := range []string{"name", "cpu_name", "arch", "cpu_cores", "os", "ipv4", "mem_total", "version"} {
		if _, present := filtered[allowed]; !present {
			t.Fatalf("allowed field %q was stripped by whitelist", allowed)
		}
	}
}

// 无关节点在他人轮换 token 的窗口内不得被误判 401（review-2026-10-25 N04）。
// 场景：B 的令牌查询在途时 A 完成轮换（全局缓存世代变化）。B 的查询必须
// 仍能鉴权成功（直读复核仍有效），且不得把结果写入正缓存。
func TestUnrelatedTokenLookupSurvivesConcurrentRotation(t *testing.T) {
	db := dbcore.GetDBInstance()
	victimID, _, err := CreateClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DeleteClient(victimID) })
	otherID, otherToken, err := CreateClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DeleteClient(otherID) })

	arrived, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	const callback = "review_n04_rotation_barrier"
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*models.Client); ok && row.UUID == otherID {
			once.Do(func() { close(arrived); <-resume })
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(callback) })

	type lookupResult struct {
		uuid string
		err  error
	}
	finished := make(chan lookupResult, 1)
	go func() {
		resolved, lookupErr := GetClientUUIDByToken(otherToken)
		finished <- lookupResult{uuid: resolved, err: lookupErr}
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("lookup barrier not reached")
	}

	// 在此期间轮换另一个节点的 token：全局世代递增，但与本 token 无关。
	if _, err := ResetClientToken(victimID); err != nil {
		t.Fatal(err)
	}
	close(resume)

	result := <-finished
	if result.err != nil || result.uuid != otherID {
		t.Fatalf("unrelated token lookup failed during another client's rotation: uuid=%q err=%v", result.uuid, result.err)
	}
	if _, ok := getCachedClientUUIDByToken(otherToken); ok {
		t.Fatal("mismatched-generation lookup must not repopulate the positive cache")
	}
}
