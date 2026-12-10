package notification

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// review-2026-11-30: offline and load notification admin endpoints must return
// 400 (not 500) on empty slices / empty UUIDs, and validate Ratio in (0, 1].
func TestNotificationAdminValidationReturns400(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.POST("/offline/enable", EnableOfflineNotification)
	r.POST("/offline/disable", DisableOfflineNotification)
	r.POST("/load/delete", DeleteLoadNotification)
	r.POST("/load/edit", EditLoadNotification)
	r.POST("/load/add", AddLoadNotification)

	cases := []struct {
		name string
		path string
		body string
	}{
		{"enable empty slice", "/offline/enable", `[]`},
		{"enable empty uuid", "/offline/enable", `[""]`},
		{"disable empty slice", "/offline/disable", `[]`},
		{"disable empty uuid", "/offline/disable", `["  "]`},
		{"delete load empty ids", "/load/delete", `{"id":[]}`},
		{"edit load empty slice", "/load/edit", `[]`},
		{"edit load ratio zero", "/load/edit", `[{"id":1,"name":"cpu","clients":["c1"],"metric":"cpu","threshold":80,"ratio":0,"interval":5}]`},
		{"edit load ratio negative", "/load/edit", `[{"id":1,"name":"cpu","clients":["c1"],"metric":"cpu","threshold":80,"ratio":-0.2,"interval":5}]`},
		{"edit load ratio > 1", "/load/edit", `[{"id":1,"name":"cpu","clients":["c1"],"metric":"cpu","threshold":80,"ratio":1.5,"interval":5}]`},
		{"add load invalid metric", "/load/add", `{"name":"bad","clients":["c1"],"metric":"Client","threshold":80,"ratio":0.5,"interval":5}`},
		{"add load negative threshold", "/load/add", `{"name":"bad","clients":["c1"],"metric":"cpu","threshold":-1,"ratio":0.5,"interval":5}`},
		{"edit load invalid metric", "/load/edit", `[{"id":1,"name":"bad","clients":["c1"],"metric":"unknown","threshold":80,"ratio":0.5,"interval":5}]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: got status %d, want 400 (body=%s)", tc.name, w.Code, w.Body.String())
			}
		})
	}
}
