package admin

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// review-2026-12-10: ping task creation/editing strictly validates type, interval,
// target, and name, and OrderPingTask does not echo raw unescaped input.
func TestPingTaskValidationAndOrderErrorSanitization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/ping/add", AddPingTask)
	r.POST("/ping/edit", EditPingTask)
	r.POST("/ping/delete", DeletePingTask)
	r.POST("/ping/order", OrderPingTask)

	badAddPayloads := []struct {
		name string
		body string
	}{
		{"invalid type", `{"clients":["c1"],"name":"n","target":"1.1.1.1","type":"udp","interval":60}`},
		{"interval too low", `{"clients":["c1"],"name":"n","target":"1.1.1.1","type":"icmp","interval":5}`},
		{"interval too high", `{"clients":["c1"],"name":"n","target":"1.1.1.1","type":"icmp","interval":90000}`},
		{"target control char", `{"clients":["c1"],"name":"n","target":"1.1.1.1\nfoo","type":"icmp","interval":60}`},
		{"target too long", `{"clients":["c1"],"name":"n","target":"` + strings.Repeat("a", 2049) + `","type":"http","interval":60}`},
		{"name too long", `{"clients":["c1"],"name":"` + strings.Repeat("n", 129) + `","target":"1.1.1.1","type":"icmp","interval":60}`},
		{"name control char", `{"clients":["c1"],"name":"bad\rname","target":"1.1.1.1","type":"icmp","interval":60}`},
	}
	for _, tc := range badAddPayloads {
		t.Run("add/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/ping/add", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status=%d want 400 (body=%s)", tc.name, w.Code, w.Body.String())
			}
		})
	}

	badEditPayloads := []string{
		`{"tasks":[]}`,
		`{"tasks":[{"id":0,"name":"n","target":"1.1.1.1","type":"icmp","interval":60}]}`,
		`{"tasks":[{"id":1,"name":"n","target":"1.1.1.1","type":"bad","interval":60}]}`,
		`{"tasks":[{"id":1,"name":"n","target":"1.1.1.1","type":"tcp","interval":3}]}`,
	}
	for _, body := range badEditPayloads {
		req := httptest.NewRequest(http.MethodPost, "/ping/edit", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("edit %s: status=%d want 400 (body=%s)", body, w.Code, w.Body.String())
		}
	}

	// Empty delete slice -> 400.
	delReq := httptest.NewRequest(http.MethodPost, "/ping/delete", bytes.NewBufferString(`{"id":[]}`))
	delReq.Header.Set("Content-Type", "application/json")
	delW := httptest.NewRecorder()
	r.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusBadRequest {
		t.Fatalf("empty delete: status=%d want 400", delW.Code)
	}

	// OrderPingTask rejects bad ID without echoing raw input.
	orderReq := httptest.NewRequest(http.MethodPost, "/ping/order", bytes.NewBufferString(`{"<script>alert(1)</script>":1}`))
	orderReq.Header.Set("Content-Type", "application/json")
	orderW := httptest.NewRecorder()
	r.ServeHTTP(orderW, orderReq)
	if orderW.Code != http.StatusBadRequest {
		t.Fatalf("order bad id: status=%d want 400", orderW.Code)
	}
	if strings.Contains(orderW.Body.String(), "<script>") {
		t.Fatalf("OrderPingTask echoed raw input in error response: %s", orderW.Body.String())
	}
}
