package public

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// sensitivePublicNodeKeys 是公开节点响应中绝不允许出现的键。
// 回归目标：公开节点列表必须走白名单 DTO，models.Client 新增敏感字段
// 不应自动泄漏（review-2026-10-05）。
var sensitivePublicNodeKeys = []string{"name", "ipv4", "ipv6", "remark", "token", "version"}

func seedPublicNodeClient(t *testing.T, client models.Client) {
	t.Helper()
	db := dbcore.GetDBInstance()
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("failed to seed client %s: %v", client.UUID, err)
	}
	clients.InvalidateClientCache()
	t.Cleanup(func() {
		db.Unscoped().Delete(&models.Client{}, "uuid = ?", client.UUID)
		clients.InvalidateClientCache()
	})
}

// publicNodeFixture 构造一个敏感字段全部非空的节点，任何字段泄漏都能被断言捕获。
func publicNodeFixture(uuid string, hidden bool) models.Client {
	return models.Client{
		UUID:             uuid,
		Token:            "token-" + uuid,
		Name:             "hostname-" + uuid, // agent 上报的主机名，绝不允许进入公开响应
		CpuName:          "Apple Silicon",
		Virtualization:   "kvm",
		Arch:             "arm64",
		CpuCores:         12,
		OS:               "Darwin",
		KernelVersion:    "25.2.0",
		GpuName:          "Integrated GPU",
		IPv4:             "203.0.113.7",
		IPv6:             "2001:db8::7",
		Region:           "ap-east-1",
		Remark:           "private-remark-" + uuid, // 私有备注，不输出
		PublicRemark:     "public-remark-" + uuid,  // 公开备注，保留
		MemTotal:         17179869184,
		SwapTotal:        4294967296,
		DiskTotal:        994441281536,
		Version:          "v9.9.9-test",
		Weight:           7,
		Price:            9.99,
		BillingCycle:     30,
		AutoRenewal:      true,
		Currency:         "$",
		PurchaseDate:     models.FromTime(time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)),
		ExpiredAt:        models.FromTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		Group:            "grp-prod",
		Tags:             "web;edge",
		Hidden:           hidden,
		TrafficLimit:     1099511627776, // > legacyTrafficLimitThreshold，读路径原样返回
		TrafficLimitType: "max",
		TrafficResetType: "month_start",
	}
}

func assertNoSensitiveKeys(t *testing.T, node map[string]any, where string) {
	t.Helper()
	for _, key := range sensitivePublicNodeKeys {
		if value, ok := node[key]; ok {
			t.Fatalf("%s: public node payload leaked key %q (value %#v)", where, key, value)
		}
	}
}

func requestNodesJSON(t *testing.T, router *gin.Engine) []map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "/api/nodes", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var envelope struct {
		Status string           `json:"status"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if envelope.Status != "success" {
		t.Fatalf("expected success status, got %q", envelope.Status)
	}
	return envelope.Data
}

// TestGetNodesInformationPublicWhitelistDTO 验证访客视角的 GET /api/nodes：
// 1) 敏感键（name/ipv4/ipv6/remark/token/version）不存在于 JSON；
// 2) 白名单展示字段原样输出；
// 3) Hidden 节点不出现。
func TestGetNodesInformationPublicWhitelistDTO(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	publicUUID := "publicnode-dto-public"
	hiddenUUID := "publicnode-dto-hidden"
	seedPublicNodeClient(t, publicNodeFixture(publicUUID, false))
	seedPublicNodeClient(t, publicNodeFixture(hiddenUUID, true))

	router := gin.New()
	router.GET("/api/nodes", GetNodesInformation)

	nodes := requestNodesJSON(t, router)

	var publicNode map[string]any
	for _, node := range nodes {
		if node["uuid"] == hiddenUUID {
			t.Fatalf("hidden node %s must not appear in public response", hiddenUUID)
		}
		if node["uuid"] == publicUUID {
			publicNode = node
		}
	}
	if publicNode == nil {
		t.Fatalf("public node %s missing from response", publicUUID)
	}
	assertNoSensitiveKeys(t, publicNode, "GET /api/nodes")

	// 白名单字段逐项核对（对照前端 home/node-detail 实际消费的展示字段）。
	expectations := map[string]any{
		"cpu_name":           "Apple Silicon",
		"virtualization":     "kvm",
		"arch":               "arm64",
		"cpu_cores":          float64(12),
		"os":                 "Darwin",
		"kernel_version":     "25.2.0",
		"gpu_name":           "Integrated GPU",
		"region":             "ap-east-1",
		"public_remark":      "public-remark-" + publicUUID,
		"mem_total":          float64(17179869184),
		"swap_total":         float64(4294967296),
		"disk_total":         float64(994441281536),
		"weight":             float64(7),
		"price":              9.99,
		"billing_cycle":      float64(30),
		"auto_renewal":       true,
		"currency":           "$",
		"group":              "grp-prod",
		"tags":               "web;edge",
		"traffic_limit":      float64(1099511627776),
		"traffic_limit_type": "max",
		"traffic_reset_type": "month_start",
	}
	for key, want := range expectations {
		got, ok := publicNode[key]
		if !ok {
			t.Fatalf("whitelist key %q missing from public node payload", key)
		}
		if got != want {
			t.Fatalf("whitelist key %q = %#v, want %#v", key, got, want)
		}
	}
	// 时间字段：非零即可（序列化格式由 LocalTime 决定，这里只保证透传）。
	for _, key := range []string{"purchase_date", "expired_at", "created_at", "updated_at"} {
		if publicNode[key] == "" || publicNode[key] == nil {
			t.Fatalf("whitelist time key %q missing/empty in public node payload", key)
		}
	}
}

// TestGetNodesInformationAdminStillPublicDTO 验证 admin 走同一 handler 时的既有行为：
// 可见 Hidden 节点（分支保留），但响应同样是无敏感键的白名单 DTO
// （改动前 admin 在该端点拿到的敏感字段同样是赋空后的值）。
func TestGetNodesInformationAdminStillPublicDTO(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	publicUUID := "publicnode-admin-public"
	hiddenUUID := "publicnode-admin-hidden"
	seedPublicNodeClient(t, publicNodeFixture(publicUUID, false))
	seedPublicNodeClient(t, publicNodeFixture(hiddenUUID, true))

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", api.RoleAdmin)
		c.Next()
	})
	router.GET("/api/nodes", GetNodesInformation)

	nodes := requestNodesJSON(t, router)

	seen := make(map[string]map[string]any, len(nodes))
	for _, node := range nodes {
		if uuid, ok := node["uuid"].(string); ok {
			seen[uuid] = node
		}
		assertNoSensitiveKeys(t, node, "GET /api/nodes (admin)")
	}
	if _, ok := seen[hiddenUUID]; !ok {
		t.Fatalf("admin must still see hidden node %s", hiddenUUID)
	}
	if _, ok := seen[publicUUID]; !ok {
		t.Fatalf("admin lost visible node %s", publicUUID)
	}
}
