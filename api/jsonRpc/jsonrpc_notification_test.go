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
	req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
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

// review-2026-12-10 M-M8: POST /api/rpc2 enforces application/json Content-Type
// and caps JSON-RPC batch array length at maxRPCBatchSize.
func TestHTTPPostRPC2ContentTypeAndBatchCap(t *testing.T) {
	router := gin.New()
	router.POST("/api/rpc2", OnRpcRequest)

	// Missing or non-JSON Content-Type -> 415 Unsupported Media Type.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"rpc.ping"}`))
	req.Header.Set("Content-Type", "text/plain")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain Content-Type, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Oversized batch (> maxRPCBatchSize) -> 400 InvalidRequest.
	var batch bytes.Buffer
	batch.WriteByte('[')
	for i := 0; i < maxRPCBatchSize+1; i++ {
		if i > 0 {
			batch.WriteByte(',')
		}
		batch.WriteString(`{"jsonrpc":"2.0","id":1,"method":"rpc.ping"}`)
	}
	batch.WriteByte(']')
	rec2 := performRPCPost(t, batch.String())
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for batch size > %d, got %d (%s)", maxRPCBatchSize, rec2.Code, rec2.Body.String())
	}
}
