package jsonRpc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/wait/wait/utils/rpc"
)

func TestGetMeHandlesAPIKeyAdminWithoutUser(t *testing.T) {
	resp, jerr := getMe(rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Permission: "admin",
		UserUUID:   apiKeyAdminUUID,
	}), nil)
	if jerr != nil {
		t.Fatalf("expected getMe to succeed for API-key admin, got error: %v", jerr)
	}

	payload := mustDecodeJSONRPCValue(t, resp)
	if loggedIn, ok := payload["logged_in"].(bool); !ok || !loggedIn {
		t.Fatalf("expected logged_in=true, got %#v", payload["logged_in"])
	}
	if username, ok := payload["username"].(string); !ok || username != "api_key" {
		t.Fatalf("expected api_key username, got %#v", payload["username"])
	}
	if uuid, ok := payload["uuid"].(string); !ok || uuid != apiKeyAdminUUID {
		t.Fatalf("expected api key admin uuid %q, got %#v", apiKeyAdminUUID, payload["uuid"])
	}
}

func TestGetMeResolvesClientUUIDFromToken(t *testing.T) {
	prev := resolveClientUUIDByToken
	resolveClientUUIDByToken = func(token string) (string, error) {
		if token != "token-1" {
			t.Fatalf("unexpected token %q", token)
		}
		return "client-uuid-1", nil
	}
	t.Cleanup(func() {
		resolveClientUUIDByToken = prev
	})

	resp, jerr := getMe(rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Permission:  "client",
		ClientToken: "token-1",
	}), nil)
	if jerr != nil {
		t.Fatalf("expected getMe to succeed for client, got error: %v", jerr)
	}

	payload := mustDecodeJSONRPCValue(t, resp)
	if uuid, ok := payload["uuid"].(string); !ok || uuid != "client-uuid-1" {
		t.Fatalf("expected resolved client uuid, got %#v", payload["uuid"])
	}
}

func TestGetNodeRecentStatusFailsWhenHiddenLookupFails(t *testing.T) {
	prev := loadHiddenClientUUIDMap
	loadHiddenClientUUIDMap = func() (map[string]bool, error) {
		return nil, errors.New("db unavailable")
	}
	t.Cleanup(func() {
		loadHiddenClientUUIDMap = prev
	})

	resp, jerr := getNodeRecentStatus(
		rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{Permission: "guest"}),
		rpc.NewRequest("1", "common:getNodeRecentStatus", map[string]any{"uuid": "client-1"}),
	)
	if resp != nil {
		t.Fatalf("expected no response payload on error, got %#v", resp)
	}
	if jerr == nil {
		t.Fatal("expected hidden lookup failure to return an error")
	}
	if jerr.Code != rpc.InternalError {
		t.Fatalf("expected internal error code %d, got %d", rpc.InternalError, jerr.Code)
	}
}

func mustDecodeJSONRPCValue(t *testing.T, v any) map[string]any {
	t.Helper()

	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	return out
}
