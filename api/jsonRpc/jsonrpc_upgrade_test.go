package jsonRpc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
)

// TestOnRpcRequestWebSocketUpgradeFailure verifies that a plain HTTP GET
// request to /api/rpc2 (i.e. not a WebSocket upgrade) returns a 400 error
// without panicking. This guards against accidentally using the WebSocket
// connection before the upgrade error is checked.
func TestOnRpcRequestWebSocketUpgradeFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Initialize the database/config backing used by OnRpcRequest.
	_ = dbcore.GetDBInstance()

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	req, _ := http.NewRequest(http.MethodGet, "/api/rpc2", nil)
	c.Request = req

	OnRpcRequest(c)

	if writer.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, writer.Code)
	}
	body := writer.Body.String()
	if body == "" {
		t.Fatal("expected non-empty error response body")
	}
}
