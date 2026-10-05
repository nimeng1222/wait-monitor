package rpc

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// review-2026-07-26 P0-3：/api/rpc2 是未认证端点，限流器按「每个 HTTP 请求」计数，
// 所以批量长度就是限流的放大系数。这里锁住上限行为。

func batchBody(n int) []byte {
	items := make([]string, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"common:getNodes"}`, i))
	}
	return []byte("[" + strings.Join(items, ",") + "]")
}

func TestParseRequestsAcceptsBatchAtLimit(t *testing.T) {
	reqs, jerr := ParseRequests(batchBody(MaxBatchSize))
	if jerr != nil {
		t.Fatalf("batch of exactly MaxBatchSize should parse, got error: %+v", jerr)
	}
	if len(reqs) != MaxBatchSize {
		t.Fatalf("expected %d requests, got %d", MaxBatchSize, len(reqs))
	}
}

func TestParseRequestsRejectsOversizedBatch(t *testing.T) {
	_, jerr := ParseRequests(batchBody(MaxBatchSize + 1))
	if jerr == nil {
		t.Fatal("batch larger than MaxBatchSize must be rejected")
	}
	if jerr.Code != InvalidRequest {
		t.Fatalf("expected InvalidRequest (%d), got %d", InvalidRequest, jerr.Code)
	}
	if !strings.Contains(jerr.Message, "batch too large") {
		t.Fatalf("unexpected message: %q", jerr.Message)
	}
}

// 放大攻击的具体形态：1MB body 塞满最小 JSON-RPC 对象。修复前这会被完整执行。
func TestParseRequestsRejectsOneMegabyteBatch(t *testing.T) {
	var items []string
	for len(strings.Join(items, ",")) < 1<<20 {
		items = append(items, `{"jsonrpc":"2.0","id":1,"method":"common:getNodes"}`)
	}
	body := []byte("[" + strings.Join(items, ",") + "]")

	var probe []json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		t.Fatalf("test fixture is not valid JSON: %v", err)
	}
	if len(probe) <= MaxBatchSize {
		t.Fatalf("fixture should exceed the limit, got %d elements", len(probe))
	}

	if _, jerr := ParseRequests(body); jerr == nil {
		t.Fatalf("1MB batch of %d elements must be rejected", len(probe))
	}
}

func TestParseRequestsStillAcceptsSingleObject(t *testing.T) {
	reqs, jerr := ParseRequests([]byte(`{"jsonrpc":"2.0","id":1,"method":"common:getNodes"}`))
	if jerr != nil {
		t.Fatalf("single request must still parse, got: %+v", jerr)
	}
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
}
