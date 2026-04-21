package client

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestUploadBasicInfoRejectsInvalidNumericFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/api/clients/basic-info", func(c *gin.Context) {
		c.Set("client_uuid", "test-client-1")
		UploadBasicInfo(c)
	})

	tests := []struct {
		name string
		body map[string]interface{}
	}{
		{
			name: "missing cpu_cores",
			body: map[string]interface{}{
				"mem_total":  float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "cpu_cores wrong type",
			body: map[string]interface{}{
				"cpu_cores": "4",
				"mem_total": float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "negative mem_total",
			body: map[string]interface{}{
				"cpu_cores": float64(4),
				"mem_total": float64(-1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "disk_total too large",
			body: map[string]interface{}{
				"cpu_cores": float64(4),
				"mem_total": float64(1),
				"swap_total": float64(1),
				"disk_total": 1e30,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}

			req, _ := http.NewRequest(http.MethodPost, "/api/clients/basic-info", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d, body=%s", w.Code, w.Body.String())
			}
		})
	}
}
