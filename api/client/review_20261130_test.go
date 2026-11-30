package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
)

// review-2026-11-30 N19: RegisterClient validates name length (<= 64 runes),
// rejects control characters, and writes an audit log entry on auto-registration.
func TestRegisterClientValidatesNameAndLogsAuditEntry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()

	originalKey, _ := config.GetAs[string](config.AutoDiscoveryKeyKey, "")
	t.Cleanup(func() {
		_ = config.SetMany(map[string]any{config.AutoDiscoveryKeyKey: originalKey})
	})
	const testKey = "auto-key-valid-123456"
	if err := config.SetMany(map[string]any{config.AutoDiscoveryKeyKey: testKey}); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.POST("/register", RegisterClient)

	// 1. Name > 64 runes rejected with 400.
	longName := strings.Repeat("a", 65)
	req, _ := http.NewRequest(http.MethodPost, "/register?name="+url.QueryEscape(longName), nil)
	req.Header.Set("Authorization", "Bearer "+testKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for name > 64 runes, got %d (%s)", w.Code, w.Body.String())
	}

	// 2. Control character in name rejected with 400.
	req2, _ := http.NewRequest(http.MethodPost, "/register?name="+url.QueryEscape("bad\nname"), nil)
	req2.Header.Set("Authorization", "Bearer "+testKey)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for control char in name, got %d (%s)", w2.Code, w2.Body.String())
	}

	// 3. Valid name succeeds and queues audit log entry.
	req3, _ := http.NewRequest(http.MethodPost, "/register?name=edge-node-1", nil)
	req3.Header.Set("Authorization", "Bearer "+testKey)
	w3 := httptest.NewRecorder()
	router.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid name, got %d (%s)", w3.Code, w3.Body.String())
	}
	var resp struct {
		Data struct {
			UUID string `json:"uuid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w3.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.UUID == "" {
		t.Fatal("expected created client UUID")
	}
	t.Cleanup(func() {
		_ = clients.DeleteClient(resp.Data.UUID)
		_ = db.Where("uuid = ?", resp.Data.UUID).Delete(&models.Log{}).Error
	})

	// Flush audit log worker asynchronously or wait briefly for batch flush.
	deadline := time.Now().Add(3 * time.Second)
	var logCount int64
	for time.Now().Before(deadline) {
		db.Model(&models.Log{}).Where("uuid = ? AND message = ?", resp.Data.UUID, "auto-register client:Auto-edge-node-1").Count(&logCount)
		if logCount > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = auditlog.EventLog // ensure package referenced
	if logCount == 0 {
		t.Fatal("expected audit log entry for auto-registered client")
	}
}

// review-2026-11-30 P2-15: feedTrafficState uses O(1) cached lookup and skips
// creating an unwindowed TrafficState for unknown or deleted client UUIDs.
func TestFeedTrafficStateSkipsUnknownClient(t *testing.T) {
	_ = dbcore.GetDBInstance()
	clients.InvalidateClientCache()
	unknownUUID := "unknown-client-p215-test"
	_ = trafficstate.Delete(unknownUUID)
	t.Cleanup(func() { _ = trafficstate.Delete(unknownUUID) })

	rep := common.Report{
		UUID:      unknownUUID,
		UpdatedAt: time.Now(),
		Network:   common.NetworkReport{TotalUp: 1234, TotalDown: 5678},
	}
	feedTrafficState(unknownUUID, rep)
	if err := trafficstate.FlushDirty(); err != nil {
		t.Fatalf("FlushDirty: %v", err)
	}

	var count int64
	if err := dbcore.GetDBInstance().Model(&models.TrafficState{}).Where("client_uuid = ?", unknownUUID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("feedTrafficState created state for unknown client: count=%d", count)
	}
}

// review-2026-11-30 P2-6: ClearPostPresence stops the pending offline timer
// and removes the in-memory presence entry for a deleted client.
func TestClearPostPresenceCancelsTimerAndRemovesState(t *testing.T) {
	uuid := "post-presence-clear-test"
	refreshPostPresence(uuid, time.Minute)

	postPresenceMu.Lock()
	_, existsBefore := postPresenceStates[uuid]
	postPresenceMu.Unlock()
	if !existsBefore {
		t.Fatal("expected postPresenceStates entry after refreshPostPresence")
	}

	ClearPostPresence(uuid)

	postPresenceMu.Lock()
	_, existsAfter := postPresenceStates[uuid]
	postPresenceMu.Unlock()
	if existsAfter {
		t.Fatal("expected ClearPostPresence to remove state")
	}
}
