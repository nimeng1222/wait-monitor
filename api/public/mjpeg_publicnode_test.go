package public

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wait/wait/api/jsonRpc"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
)

// review-2026-10-05：mjpeg 公开监控图以 guest 身份走 common:getNodes 白名单 DTO。
// DTO 不再携带 name/ipv4/ipv6，图片里的主机名/IP 泄漏面必须随字段一起消失：
// 本文件验证真实 getNodes 链路的 payload 无敏感键、且 fetchNodeData 的类型化
// 解析（map[string]publicnode.Node）取到白名单字段。解析层"不读敏感键"由
// NodeInfo 上不存在 Name/IPv4/IPv6 字段在编译期保证（旧 parseNodeInfo 已随
// DTO 化后的死分支一起删除）。

// TestFetchNodeDataGuestHasNoSensitiveKeys 走真实 getNodes 链路（guest 权限，
// 含 30s TTL 缓存），断言 mjpeg 拿到的节点不含主机名/IP，白名单字段仍在。
func TestFetchNodeDataGuestHasNoSensitiveKeys(t *testing.T) {
	_ = dbcore.GetDBInstance()
	const testUUID = "mjpeg-guest-public"
	seedPublicNodeClient(t, publicNodeFixture(testUUID, false))
	clients.InvalidateClientCache() // fetchNodeData 走 getNodes 的 TTL 缓存，播种后必须失效
	t.Cleanup(clients.InvalidateClientCache)

	nodes, _, err := fetchNodeData(context.Background())
	if err != nil {
		t.Fatalf("fetchNodeData failed: %v", err)
	}
	var found *NodeInfo
	for i := range nodes {
		if nodes[i].UUID == testUUID {
			found = &nodes[i]
		}
	}
	if found == nil {
		t.Fatalf("node %s missing from fetchNodeData result (%d nodes)", testUUID, len(nodes))
	}
	if found.Region != "ap-east-1" || found.Virtualization != "kvm" {
		t.Fatalf("whitelist fields lost for %s: region=%q virtualization=%q", testUUID, found.Region, found.Virtualization)
	}

	// wire 级断言：同一 guest 链路的原始 payload 不含任何敏感键。
	resp := jsonRpc.OnInternalRequest(context.Background(), "guest", "common:getNodes", nil)
	if resp.Error != nil {
		t.Fatalf("getNodes failed: %+v", resp.Error)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("failed to marshal getNodes result: %v", err)
	}
	var payload map[string]map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("failed to decode getNodes result: %v", err)
	}
	node, ok := payload[testUUID]
	if !ok {
		t.Fatalf("node %s missing from raw getNodes payload", testUUID)
	}
	for _, key := range sensitivePublicNodeKeys {
		if value, leak := node[key]; leak {
			t.Fatalf("mjpeg guest getNodes payload leaked key %q (value %#v)", key, value)
		}
	}
}
