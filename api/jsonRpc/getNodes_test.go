package jsonRpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// sensitivePublicNodeKeysJSONRpc 是 common:getNodes 非 admin 响应中绝不允许出现的键。
// 回归目标：getNodes 访客路径必须走白名单 DTO（api/publicnode），
// 原黑名单赋空/打码逻辑（含 IP 打码分支）已删除，
// models.Client 新增敏感字段不应自动泄漏（review-2026-10-05）。
var sensitivePublicNodeKeysJSONRpc = []string{"name", "ipv4", "ipv6", "remark", "token", "version"}

func seedGetNodesClient(t *testing.T, client models.Client) {
	t.Helper()
	db := dbcore.GetDBInstance()
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("failed to seed client %s: %v", client.UUID, err)
	}
	clients.InvalidateClientCache() // getNodes 读 30s TTL 缓存，播种后必须失效
	t.Cleanup(func() {
		db.Unscoped().Delete(&models.Client{}, "uuid = ?", client.UUID)
		clients.InvalidateClientCache()
	})
}

// getNodesFixture 构造敏感字段全部非空的节点，任何泄漏都能被断言捕获。
func getNodesFixture(uuid string, hidden bool) models.Client {
	return models.Client{
		UUID:             uuid,
		Token:            "token-" + uuid,
		Name:             "hostname-" + uuid,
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
		Remark:           "private-remark-" + uuid,
		PublicRemark:     "public-remark-" + uuid,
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
		TrafficLimit:     1099511627776,
		TrafficLimitType: "max",
		TrafficResetType: "month_start",
	}
}

func assertJSONRpcNodeWhitelist(t *testing.T, node map[string]any, where string) {
	t.Helper()
	for _, key := range sensitivePublicNodeKeysJSONRpc {
		if value, ok := node[key]; ok {
			t.Fatalf("%s: getNodes payload leaked key %q (value %#v)", where, key, value)
		}
	}
	expectations := map[string]any{
		"cpu_name":           "Apple Silicon",
		"arch":               "arm64",
		"cpu_cores":          float64(12),
		"os":                 "Darwin",
		"kernel_version":     "25.2.0",
		"region":             "ap-east-1",
		"public_remark":      node["public_remark"],
		"mem_total":          float64(17179869184),
		"swap_total":         float64(4294967296),
		"disk_total":         float64(994441281536),
		"weight":             float64(7),
		"price":              9.99,
		"currency":           "$",
		"group":              "grp-prod",
		"tags":               "web;edge",
		"traffic_limit":      float64(1099511627776),
		"traffic_limit_type": "max",
		"traffic_reset_type": "month_start",
	}
	for key, want := range expectations {
		got, ok := node[key]
		if !ok {
			t.Fatalf("%s: whitelist key %q missing from getNodes payload", where, key)
		}
		if got != want {
			t.Fatalf("%s: whitelist key %q = %#v, want %#v", where, key, got, want)
		}
	}
	if node["public_remark"] == "" || node["public_remark"] == nil {
		t.Fatalf("%s: public_remark must be preserved in getNodes payload", where)
	}
}

// TestGetNodesGuestReturnsWhitelistDTO 验证访客全量调用：
// 响应为 uuid → 白名单 DTO，敏感键不存在，Hidden 节点不出现。
func TestGetNodesGuestReturnsWhitelistDTO(t *testing.T) {
	_ = dbcore.GetDBInstance()
	publicUUID := "rpc-getnodes-public"
	hiddenUUID := "rpc-getnodes-hidden"
	seedGetNodesClient(t, getNodesFixture(publicUUID, false))
	seedGetNodesClient(t, getNodesFixture(hiddenUUID, true))

	resp := OnInternalRequest(context.Background(), "guest", "common:getNodes", nil)
	if resp.Error != nil {
		t.Fatalf("expected success, got error: %+v", resp.Error)
	}

	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("failed to marshal result: %v", err)
	}
	var nodes map[string]map[string]any
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatalf("failed to decode result: %v", err)
	}

	for uuid, node := range nodes {
		if uuid == hiddenUUID {
			t.Fatalf("hidden node %s must not appear in guest getNodes response", hiddenUUID)
		}
		if uuid == publicUUID {
			assertJSONRpcNodeWhitelist(t, node, "getNodes(list)")
		}
	}
	if nodes[publicUUID] == nil {
		t.Fatalf("public node %s missing from getNodes response", publicUUID)
	}
}

// TestGetNodesGuestSingleUUIDReturnsWhitelistDTO 验证带 uuid 参数的单节点查询，
// 敏感键同样不得出现（打码后的 IP 也不允许：IP 根本不进入公开响应）。
func TestGetNodesGuestSingleUUIDReturnsWhitelistDTO(t *testing.T) {
	_ = dbcore.GetDBInstance()
	publicUUID := "rpc-getnodes-single"
	seedGetNodesClient(t, getNodesFixture(publicUUID, false))

	resp := OnInternalRequest(context.Background(), "guest", "common:getNodes", map[string]any{"uuid": publicUUID})
	if resp.Error != nil {
		t.Fatalf("expected success, got error: %+v", resp.Error)
	}

	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("failed to marshal result: %v", err)
	}
	var node map[string]any
	if err := json.Unmarshal(raw, &node); err != nil {
		t.Fatalf("failed to decode result: %v", err)
	}
	if node["uuid"] != publicUUID {
		t.Fatalf("expected uuid %s, got %#v", publicUUID, node["uuid"])
	}
	assertJSONRpcNodeWhitelist(t, node, "getNodes(single)")
}

// TestGetNodesAdminKeepsFullModel 验证 admin 路径行为：
// 返回完整非秘密管理字段（含 name/ipv4/ipv6/remark/version 与 Hidden 节点），
// 同时因 models.Client.Token 已标注 json:"-"（review-2026-12-10），token 不再被序列化。
func TestGetNodesAdminKeepsFullModel(t *testing.T) {
	_ = dbcore.GetDBInstance()
	publicUUID := "rpc-getnodes-admin-public"
	hiddenUUID := "rpc-getnodes-admin-hidden"
	seedGetNodesClient(t, getNodesFixture(publicUUID, false))
	seedGetNodesClient(t, getNodesFixture(hiddenUUID, true))

	resp := OnInternalRequest(context.Background(), "admin", "common:getNodes", nil)
	if resp.Error != nil {
		t.Fatalf("expected success, got error: %+v", resp.Error)
	}

	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("failed to marshal result: %v", err)
	}
	var nodes map[string]map[string]any
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatalf("failed to decode result: %v", err)
	}

	adminNode, ok := nodes[publicUUID]
	if !ok {
		t.Fatalf("admin lost node %s", publicUUID)
	}
	// review-2026-12-10: models.Client.Token is json:"-" and must NEVER serialize in common:getNodes.
	if tok, exists := adminNode["token"]; exists {
		t.Fatalf("admin common:getNodes must omit secret token field, got %#v", tok)
	}
	// 非秘密管理字段完整保留。
	fullFieldExpectations := map[string]any{
		"name":          "hostname-" + publicUUID,
		"ipv4":          "203.0.113.7",
		"ipv6":          "2001:db8::7",
		"remark":        "private-remark-" + publicUUID,
		"public_remark": "public-remark-" + publicUUID,
		"version":       "v9.9.9-test",
		"group":         "grp-prod",
		"tags":          "web;edge",
		"price":         9.99,
		"cpu_name":      "Apple Silicon",
		"os":            "Darwin",
		"mem_total":     float64(17179869184),
		"traffic_limit": float64(1099511627776),
	}
	for key, want := range fullFieldExpectations {
		if got := adminNode[key]; got != want {
			t.Fatalf("admin node key %q = %#v, want %#v (admin behavior must not change)", key, got, want)
		}
	}
	if _, ok := nodes[hiddenUUID]; !ok {
		t.Fatalf("admin must still see hidden node %s", hiddenUUID)
	}
}
