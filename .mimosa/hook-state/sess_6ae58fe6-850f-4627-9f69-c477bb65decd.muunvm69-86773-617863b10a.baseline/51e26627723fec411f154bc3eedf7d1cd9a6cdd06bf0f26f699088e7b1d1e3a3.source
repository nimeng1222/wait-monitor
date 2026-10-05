package client

import (
	"testing"
	"time"

	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// 端到端回归：真实 JSON 上报（含 network.bootId）→ 准入解码（DisallowUnknownFields）
// → 校验 → 流量状态机 → 周期用量读取。验证新 agent 载荷被 hub 完整接受，
// 且重启（bootId 变化）后周期用量续算不丢、不重复。review-2026-10-05
func TestIngestClientReportJSONFeedsTrafficStateMachine(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}, &models.Record{}, &models.TrafficState{}); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	restore := dbcore.OverrideDBForTest(db)
	defer restore()

	const uuid = "traffic-e2e-client"
	seed := models.Client{
		UUID:             uuid,
		Token:            "traffic-e2e-token",
		Name:             "traffic e2e",
		TrafficResetType: "month_start",
	}
	if err := db.Create(&seed).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	clients.InvalidateClientCache()
	t.Cleanup(clients.InvalidateClientCache)
	defer api.Records.Delete(uuid)

	// 手写 JSON（而非 struct 序列化）：锚定线上协议字段名，bootId 必须
	// 被 DisallowUnknownFields 的严格解码接受。
	firstReport := []byte(`{
		"cpu": {"usage": 1},
		"network": {"up": 0, "down": 0, "totalUp": 1000, "totalDown": 800, "bootId": "boot-1"},
		"heartbeat_interval": 1
	}`)
	if _, err := IngestClientReportJSON(uuid, firstReport); err != nil {
		t.Fatalf("ingest with bootId rejected: %v", err)
	}

	secondReport := []byte(`{
		"cpu": {"usage": 1},
		"network": {"up": 0, "down": 0, "totalUp": 1500, "totalDown": 1200, "bootId": "boot-1"},
		"heartbeat_interval": 1
	}`)
	if _, err := IngestClientReportJSON(uuid, secondReport); err != nil {
		t.Fatalf("second ingest rejected: %v", err)
	}

	client := seed
	latest := &common.Report{
		Network:   common.NetworkReport{TotalUp: 300, TotalDown: 200, BootID: "boot-2"},
		UpdatedAt: time.Now(),
	}
	up, down := trafficstate.CycleUsage(uuid, client, latest)
	// 500/400 为重启前已入账用量；重启对齐后必须原样保留（不丢、不重复）。
	if up != 500 || down != 400 {
		t.Fatalf("cycle after reboot = (%d, %d), want (500, 400)", up, down)
	}

	// 老形态上报（无 bootId）依旧被接受，且不产生/不污染状态机 boot 标识。
	legacyReport := []byte(`{
		"cpu": {"usage": 1},
		"network": {"up": 0, "down": 0, "totalUp": 1600, "totalDown": 1300},
		"heartbeat_interval": 1
	}`)
	if _, err := IngestClientReportJSON(uuid, legacyReport); err != nil {
		t.Fatalf("legacy ingest rejected: %v", err)
	}

	var state models.TrafficState
	if err := db.First(&state, "client_uuid = ?", uuid).Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.BootID != "boot-2" {
		t.Fatalf("state boot = %q, want boot-2 (legacy reports must not touch boot id)", state.BootID)
	}
}
