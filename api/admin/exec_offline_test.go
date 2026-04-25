package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/tasks"
)

func TestExecReturns400WhenNoClientsConnected(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	originalConnectedClients := execConnectedClients
	originalCreateTask := execCreateTask
	defer func() {
		execAllowed = originalAllowed
		execConnectedClients = originalConnectedClients
		execCreateTask = originalCreateTask
	}()

	execAllowed = func() (bool, error) { return true, nil }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{} // no clients online
	}
	execCreateTask = func(_ string, _ []string, _ string, _ tasks.CreateTaskOptions) error {
		return errNoConnectedExecClients
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "system_info",
		"clients": []string{"client-offline"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for no connected clients, got %d: %s", w.Code, w.Body.String())
	}
}

func TestExecReturns400WhenAllClientsOffline(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	originalConnectedClients := execConnectedClients
	defer func() {
		execAllowed = originalAllowed
		execConnectedClients = originalConnectedClients
	}()

	execAllowed = func() (bool, error) { return true, nil }
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{} // no online clients
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "system_info",
		"clients": []string{"client-a", "client-b"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when all target clients are offline, got %d: %s", w.Code, w.Body.String())
	}
}

func TestExecReturns500ForUnexpectedErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowed := execAllowed
	originalConnectedClients := execConnectedClients
	originalCreateTask := execCreateTask
	defer func() {
		execAllowed = originalAllowed
		execConnectedClients = originalConnectedClients
		execCreateTask = originalCreateTask
	}()

	execAllowed = func() (bool, error) { return true, nil }
	// At least one online client so we reach execCreateTask
	okWriter := &fakeExecWriter{}
	execConnectedClients = func() map[string]execMessageWriter {
		return map[string]execMessageWriter{"client-online": okWriter}
	}
	execCreateTask = func(_ string, _ []string, _ string, _ tasks.CreateTaskOptions) error {
		return errors.New("database connection lost")
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		c.Next()
	})
	router.POST("/exec", Exec)

	body, _ := json.Marshal(map[string]interface{}{
		"action":  "system_info",
		"clients": []string{"client-online"},
	})
	req, _ := http.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for unexpected errors, got %d: %s", w.Code, w.Body.String())
	}
}
