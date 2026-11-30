package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/ws"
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
	// 状态机主存储在内存：换库必须清空全局内存态，避免跨用例污染。
	// review-2026-10-25 N01
	trafficstate.ResetMemoryForTest()
	t.Cleanup(trafficstate.ResetMemoryForTest)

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
	trafficstate.SyncReport(uuid, client, latest) // report admission owns state transitions (review-2026-10-23 R03).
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

	// 状态机内存态由 FlushDirty 批量落库（review-2026-10-25 N01），
	// 断言持久化内容前先显式 flush 一次。
	if err := trafficstate.FlushDirty(); err != nil {
		t.Fatalf("flush traffic state: %v", err)
	}
	var state models.TrafficState
	if err := db.First(&state, "client_uuid = ?", uuid).Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.BootID != "boot-2" {
		t.Fatalf("state boot = %q, want boot-2 (legacy reports must not touch boot id)", state.BootID)
	}
}

func newReportStreamFixture(t *testing.T, beforeHandler func(*gorm.DB, string) error) (*httptest.Server, string, string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.Client{}, &models.OfflineNotification{}, &models.Incident{}, &models.IncidentEvent{}, &models.MaintenanceWindow{}); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)
	uuid, token, err := clients.CreateClientWithName("report stream revocation")
	if err != nil {
		t.Fatal(err)
	}
	resetReportCacheForTest(t)
	var handlers sync.WaitGroup
	router := gin.New()
	router.Use(api.IdentityMiddleware())
	router.GET("/api/clients/report", api.RequireRole(api.RoleClient), func(c *gin.Context) {
		handlers.Add(1)
		defer handlers.Done()
		if beforeHandler != nil {
			if err := beforeHandler(db, uuid); err != nil {
				c.AbortWithStatus(http.StatusInternalServerError)
				return
			}
		}
		WebSocketReport(c)
	})
	server := httptest.NewServer(router)
	t.Cleanup(func() {
		connectionregistry.RevokeAgent(uuid)
		server.Close()
		handlers.Wait()
		ws.DeleteConnectedClients(uuid)
		ws.DeleteLatestReport(uuid)
		ws.ClearPresence(uuid)
	})
	return server, uuid, token
}

func dialReportStream(t *testing.T, server *httptest.Server, token string) *websocket.Conn {
	t.Helper()
	headers := http.Header{"Authorization": []string{"Token " + token}}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/clients/report", headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func waitForReportCPU(t *testing.T, uuid string, usage float64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if latest, ok := ws.GetLatestReportByUUID(uuid); ok && latest.CPU.Usage == usage {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("report CPU=%g was not admitted", usage)
}

// Rotation must revoke pending and active sockets, while the replacement
// credential can establish a healthy new stream. review-2026-10-23 R02
func TestReportStreamTokenRotationRevokesPendingAndActive(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%v", active), func(t *testing.T) {
			server, uuid, token := newReportStreamFixture(t, nil)
			conn := dialReportStream(t, server, token)
			if active {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"cpu":{"usage":17}}`)); err != nil {
					t.Fatal(err)
				}
				waitForReportCPU(t, uuid, 17)
			}
			newToken, err := clients.ResetClientToken(uuid)
			if err != nil {
				t.Fatal(err)
			}
			connectionregistry.RevokeAgent(uuid)
			ws.DeleteConnectedClients(uuid)
			ws.ClearPresence(uuid)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"cpu":{"usage":91}}`))
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := conn.ReadMessage(); err == nil {
				t.Fatal("rotated stream remained open")
			}
			if latest, ok := ws.GetLatestReportByUUID(uuid); ok && latest.CPU.Usage == 91 {
				t.Fatal("rotated stream accepted a new frame")
			}
			if _, err := clients.GetClientUUIDByToken(token); err == nil {
				t.Fatal("old token still authenticates")
			}
			fresh := dialReportStream(t, server, newToken)
			if err := fresh.WriteMessage(websocket.TextMessage, []byte(`{"cpu":{"usage":23}}`)); err != nil {
				t.Fatal(err)
			}
			waitForReportCPU(t, uuid, 23)
		})
	}
}

func TestReportStreamRechecksStorageAfterAuthentication(t *testing.T) {
	server, uuid, token := newReportStreamFixture(t, func(db *gorm.DB, uuid string) error {
		// Keep the old authentication cache populated deliberately, matching a
		// lookup that refills it after rotation's invalidation. The direct storage
		// recheck must still refuse registration with the captured old credential.
		if err := db.Model(&models.Client{}).Where("uuid = ?", uuid).Update("token", "new-unrelated-token").Error; err != nil {
			return err
		}
		connectionregistry.RevokeAgent(uuid)
		return nil
	})
	conn := dialReportStream(t, server, token)
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"cpu":{"usage":91}}`))
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("stale cached credential opened a stream")
	}
	if _, ok := ws.GetLatestReportByUUID(uuid); ok {
		t.Fatal("stale credential admitted telemetry")
	}
}
