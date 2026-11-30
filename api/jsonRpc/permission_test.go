package jsonRpc

import (
	"context"
	"github.com/wait/wait/config"
	"testing"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils/rpc"
)

// TestOnInternalRequestBlocksGuestFromAdminNamespace verifies that a guest
// caller cannot invoke admin-namespaced methods.
func TestOnInternalRequestBlocksGuestFromAdminNamespace(t *testing.T) {
	_ = dbcore.GetDBInstance()
	resp := OnInternalRequest(context.Background(), "guest", "admin:listClients", nil)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error == nil {
		t.Fatal("expected error response for guest calling admin method")
	}
	if resp.Error.Code != rpc.PermissionDenied {
		t.Fatalf("expected PermissionDenied (%d), got %d", rpc.PermissionDenied, resp.Error.Code)
	}
}

func TestPrivateSiteInternalRPCAgentCannotReadDashboard(t *testing.T) {
	_ = dbcore.GetDBInstance()
	previous, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	t.Cleanup(func() { config.Set(config.PrivateSiteKey, previous) })
	if err := config.Set(config.PrivateSiteKey, true); err != nil {
		t.Fatal(err)
	}
	resp := OnInternalRequest(context.Background(), "client", "common:getNodes", nil)
	if resp.Error == nil || resp.Error.Code != rpc.PermissionDenied {
		t.Fatal("Agent credential unlocked private internal RPC")
	}
}

// TestOnInternalRequestBlocksGuestFromClientNamespace verifies that a guest
// caller cannot invoke client-namespaced methods.
func TestOnInternalRequestBlocksGuestFromClientNamespace(t *testing.T) {
	_ = dbcore.GetDBInstance()
	resp := OnInternalRequest(context.Background(), "guest", "client:report", nil)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error == nil {
		t.Fatal("expected error response for guest calling client method")
	}
	if resp.Error.Code != rpc.PermissionDenied {
		t.Fatalf("expected PermissionDenied (%d), got %d", rpc.PermissionDenied, resp.Error.Code)
	}
}

// TestOnInternalRequestBlocksClientFromAdminNamespace verifies that a client
// caller cannot invoke admin-namespaced methods.
func TestOnInternalRequestBlocksClientFromAdminNamespace(t *testing.T) {
	_ = dbcore.GetDBInstance()
	resp := OnInternalRequest(context.Background(), "client", "admin:listClients", nil)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error == nil {
		t.Fatal("expected error response for client calling admin method")
	}
	if resp.Error.Code != rpc.PermissionDenied {
		t.Fatalf("expected PermissionDenied (%d), got %d", rpc.PermissionDenied, resp.Error.Code)
	}
}

// TestOnInternalRequestAllowsAdminToCallAdminNamespace verifies that an admin
// caller can invoke admin-namespaced methods without permission error.
// The method likely won't exist so we expect a "method not found" error, not
// a permission error.
func TestOnInternalRequestAllowsAdminToCallAdminNamespace(t *testing.T) {
	_ = dbcore.GetDBInstance()
	resp := OnInternalRequest(context.Background(), "admin", "admin:nonExistentMethod", nil)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	// The method doesn't exist, but permission check should pass.
	// We verify it's NOT a PermissionDenied error.
	if resp.Error != nil && resp.Error.Code == rpc.PermissionDenied {
		t.Fatal("admin should not receive PermissionDenied for admin namespace")
	}
}

// TestOnInternalRequestAllowsGuestToCallCommonNamespace verifies that a guest
// caller can invoke common-namespaced methods (the method may not exist,
// but the permission gate should not block it).
func TestOnInternalRequestAllowsGuestToCallCommonNamespace(t *testing.T) {
	_ = dbcore.GetDBInstance()
	resp := OnInternalRequest(context.Background(), "guest", "common:nonExistentMethod", nil)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error != nil && resp.Error.Code == rpc.PermissionDenied {
		t.Fatal("guest should not receive PermissionDenied for common namespace")
	}
}

func TestRPCMethodAllowedUsesExplicitGuestAllowlist(t *testing.T) {
	tests := []struct {
		permission string
		method     string
		want       bool
	}{
		{permission: "guest", method: "rpc.ping", want: true},
		{permission: "guest", method: "common:getRecords", want: true},
		{permission: "guest", method: "rpc.methods", want: false},
		{permission: "guest", method: "common:nonExistentMethod", want: false},
		{permission: "client", method: "client:report", want: true},
		{permission: "client", method: "admin:listClients", want: false},
		{permission: "admin", method: "admin:listClients", want: true},
	}
	for _, test := range tests {
		if got := rpcMethodAllowed(test.permission, test.method); got != test.want {
			t.Errorf("rpcMethodAllowed(%q, %q) = %t, want %t", test.permission, test.method, got, test.want)
		}
	}
}

func TestRPCRequestCostClassifiesExpensiveMethods(t *testing.T) {
	tests := []struct {
		request *rpc.JsonRpcRequest
		want    int64
	}{
		{request: nil, want: 1},
		{request: rpc.NewRequest(1, "common:getRecords", nil), want: 20},
		{request: rpc.NewRequest(1, "common:getNodes", nil), want: 10},
		{request: rpc.NewRequest(1, "common:getNodes", map[string]any{"uuid": "node-1"}), want: 2},
		{request: rpc.NewRequest(1, "common:getNodesLatestStatus", map[string]any{"uuids": []any{"node-1", "node-2"}}), want: 3},
		{request: rpc.NewRequest(1, "common:getNodeRecentStatus", nil), want: 3},
		{request: rpc.NewRequest(1, "rpc.help", nil), want: 5},
		{request: rpc.NewRequest(1, "rpc.ping", nil), want: 1},
	}
	for _, test := range tests {
		if got := rpcRequestCost(test.request); got != test.want {
			t.Errorf("rpcRequestCost(%v) = %d, want %d", test.request, got, test.want)
		}
	}
}

// TestParseRequestsRejectsEmptyBody ensures that an empty body is properly
// rejected as a parse error.
func TestParseRequestsRejectsEmptyBody(t *testing.T) {
	_, err := rpc.ParseRequests([]byte(""))
	if err == nil {
		t.Fatal("expected error for empty body")
	}
	if err.Code != rpc.ParseError {
		t.Fatalf("expected ParseError (%d), got %d", rpc.ParseError, err.Code)
	}
}

// TestParseRequestsRejectsEmptyBatch ensures that an empty JSON array is
// rejected per JSON-RPC 2.0 spec.
func TestParseRequestsRejectsEmptyBatch(t *testing.T) {
	_, err := rpc.ParseRequests([]byte("[]"))
	if err == nil {
		t.Fatal("expected error for empty batch")
	}
	if err.Code != rpc.InvalidRequest {
		t.Fatalf("expected InvalidRequest (%d), got %d", rpc.InvalidRequest, err.Code)
	}
}

// TestParseRequestsAcceptsSingleRequest ensures that a single JSON-RPC
// request is parsed correctly.
func TestParseRequestsAcceptsSingleRequest(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","method":"common:getNodes","id":1}`)
	reqs, err := rpc.ParseRequests(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	if reqs[0].Method != "common:getNodes" {
		t.Fatalf("expected method common:getNodes, got %s", reqs[0].Method)
	}
}

// TestParseRequestsAcceptsBatchRequests ensures that a JSON array of
// requests is parsed into multiple items.
func TestParseRequestsAcceptsBatchRequests(t *testing.T) {
	body := []byte(`[{"jsonrpc":"2.0","method":"common:getNodes","id":1},{"jsonrpc":"2.0","method":"common:getVersion","id":2}]`)
	reqs, err := rpc.ParseRequests(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
}

// TestParseRequestsRejectsInvalidJSON ensures malformed JSON is rejected.
func TestParseRequestsRejectsInvalidJSON(t *testing.T) {
	_, err := rpc.ParseRequests([]byte("{not json"))
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
	if err.Code != rpc.ParseError {
		t.Fatalf("expected ParseError (%d), got %d", rpc.ParseError, err.Code)
	}
}
