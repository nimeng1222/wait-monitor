package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
)

func TestOpenAIMonitoringRoutesRejectGuests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", api.RoleGuest)
		c.Next()
	})
	RegisterRoutes(router)
	for _, path := range []string{
		"/api/admin/monitoring/openai/relays",
		"/api/admin/monitoring/openai/status",
	} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		writer := httptest.NewRecorder()
		router.ServeHTTP(writer, request)
		if writer.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s status=%d body=%s", path, writer.Code, writer.Body.String())
		}
	}
}
