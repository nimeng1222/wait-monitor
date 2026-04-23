package clients

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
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
