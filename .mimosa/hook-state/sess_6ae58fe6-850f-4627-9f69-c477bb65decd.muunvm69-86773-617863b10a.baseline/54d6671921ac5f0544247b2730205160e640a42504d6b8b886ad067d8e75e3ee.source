package jsonRpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/utils/rpc"
	"github.com/wait/wait/ws"
)

func performRPCPost(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	router := gin.New()
	router.POST("/api/rpc2", OnRpcRequest)
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewBufferString(body)))
	return recorder
}

func assertNoRPCResponse(t *testing.T, clientConn interface {
	SetReadDeadline(time.Time) error
	ReadMessage() (int, []byte, error)
}) {
	t.Helper()
	_ = clientConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if _, data, err := clientConn.ReadMessage(); err == nil {
		t.Fatalf("expected notification to produce no response, got %s", string(data))
	}
}

func TestDispatchNotificationExecutesWithoutResponse(t *testing.T) {
	serverConn, clientConn := startWSPair(t)
	writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), rpcResponseQueueSize)
	defer writer.close()

	inFlight := make(chan struct{}, rpcMaxInFlightCalls)
	dispatchByPermissionWithMeta(
		context.Background(),
		writer,
		inFlight,
		"guest",
		&rpc.ContextMeta{Permission: "guest"},
		rpc.NewNotification("rpc.ping", nil),
	)

	assertNoRPCResponse(t, clientConn)
}

func TestUnauthorizedNotificationDoesNotReturnError(t *testing.T) {
	serverConn, clientConn := startWSPair(t)
	writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), rpcResponseQueueSize)
	defer writer.close()

	dispatchByPermissionWithMeta(
		context.Background(),
		writer,
		make(chan struct{}, rpcMaxInFlightCalls),
		"guest",
		&rpc.ContextMeta{Permission: "guest"},
		rpc.NewNotification("admin:restricted", nil),
	)

	assertNoRPCResponse(t, clientConn)
}

func TestHTTPNotificationReturnsNoContent(t *testing.T) {
	recorder := performRPCPost(t, `{"jsonrpc":"2.0","method":"rpc.ping"}`)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected HTTP 204 for notification, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("expected empty notification response body, got %q", recorder.Body.String())
	}
}

func TestHTTPBatchKeepsArrayShapeAfterFilteringNotifications(t *testing.T) {
	recorder := performRPCPost(t, `[{"jsonrpc":"2.0","method":"rpc.ping"},{"jsonrpc":"2.0","id":7,"method":"rpc.ping"}]`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var responses []rpc.JsonRpcResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &responses); err != nil {
		t.Fatalf("expected batch response array: %v (body=%s)", err, recorder.Body.String())
	}
	if len(responses) != 1 || responses[0].ID != float64(7) {
		t.Fatalf("expected only id=7 response, got %#v", responses)
	}
}

func TestHTTPGuestCannotEnumerateRPCMethods(t *testing.T) {
	recorder := performRPCPost(t, `{"jsonrpc":"2.0","id":9,"method":"rpc.methods"}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 JSON-RPC envelope, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var response rpc.JsonRpcResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Error == nil || response.Error.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthorized RPC error, got %#v", response)
	}
}
