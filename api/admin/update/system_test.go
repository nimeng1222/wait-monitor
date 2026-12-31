package update

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/utils/systemupdate"
)

func withSystemUpdateStubs(t *testing.T) {
	t.Helper()
	oldStatus := systemUpdateStatusFn
	oldCheck := systemUpdateCheckFn
	oldPrepare := systemUpdatePrepareFn
	t.Cleanup(func() {
		systemUpdateStatusFn = oldStatus
		systemUpdateCheckFn = oldCheck
		systemUpdatePrepareFn = oldPrepare
	})
}

func TestGetSystemUpdateStatusAndCheckHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withSystemUpdateStubs(t)

	systemUpdateStatusFn = func() systemupdate.UpdateStatus {
		return systemupdate.UpdateStatus{
			CurrentVersion:   "0.1.86",
			BuildHash:        "abc123",
			SystemdManaged:   true,
			UpgradeSupported: true,
		}
	}
	router := gin.New()
	router.GET("/api/admin/update/system", GetSystemUpdateStatus)
	router.GET("/api/admin/update/system/check", CheckSystemUpdate)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/update/system", nil)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", w.Code, w.Body.String())
	}
	var statusResp struct {
		Status string                    `json:"status"`
		Data   systemupdate.UpdateStatus `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	if statusResp.Data.CurrentVersion != "0.1.86" || !statusResp.Data.UpgradeSupported {
		t.Fatalf("unexpected status payload: %+v", statusResp.Data)
	}

	systemUpdateCheckFn = func(context.Context) (*systemupdate.CheckResult, error) {
		return &systemupdate.CheckResult{
			CurrentVersion: "0.1.86",
			LatestVersion:  "v0.1.87",
			HasUpdate:      true,
		}, nil
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/admin/update/system/check", nil)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"latest_version":"v0.1.87"`) {
		t.Fatalf("check response code=%d body=%s", w.Code, w.Body.String())
	}

	systemUpdateCheckFn = func(context.Context) (*systemupdate.CheckResult, error) {
		return nil, systemupdate.ErrNetwork
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/admin/update/system/check", nil)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "网络连接失败") {
		t.Fatalf("expected Chinese network error, code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestUpgradeSystemBlocksAPIKeyAndValidatesRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withSystemUpdateStubs(t)

	called := false
	systemUpdatePrepareFn = func(ctx context.Context, version string) (*systemupdate.UpgradeResult, error) {
		called = true
		return &systemupdate.UpgradeResult{FromVersion: "0.1.86", ToVersion: "v0.1.87", Restarting: true}, nil
	}

	router := gin.New()
	router.POST("/api/admin/update/system/upgrade", func(c *gin.Context) {
		if c.GetHeader("X-Test-API-Key") == "1" {
			c.Set("api_key", "secret-key")
		}
		if c.GetHeader("X-Test-Actor") == "admin-uuid" {
			c.Set("uuid", "admin-uuid")
		}
		UpgradeSystem(c)
	})

	body := []byte(`{"version":"v0.1.87"}`)

	// API key must be rejected without invoking PrepareUpgrade.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/update/system/upgrade", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-API-Key", "1")
	req.Header.Set("X-Test-Actor", "admin-uuid")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || called {
		t.Fatalf("API key should be blocked: code=%d called=%v body=%s", w.Code, called, w.Body.String())
	}

	// Invalid JSON rejected.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/update/system/upgrade", bytes.NewBufferString("{bad"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Actor", "admin-uuid")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || called {
		t.Fatalf("invalid JSON should be rejected: code=%d called=%v", w.Code, called)
	}

	// Valid session request passes version through.
	var gotVersion string
	systemUpdatePrepareFn = func(ctx context.Context, version string) (*systemupdate.UpgradeResult, error) {
		gotVersion = version
		return &systemupdate.UpgradeResult{FromVersion: "0.1.86", ToVersion: "v0.1.87", Restarting: true}, nil
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/update/system/upgrade", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Actor", "admin-uuid")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || gotVersion != "v0.1.87" {
		t.Fatalf("upgrade request failed: code=%d version=%q body=%s", w.Code, gotVersion, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"to_version":"v0.1.87"`) {
		t.Fatalf("missing upgrade result: %s", w.Body.String())
	}
}

func TestUpgradeSystemErrorStatusMappingAndChineseMessages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withSystemUpdateStubs(t)
	router := gin.New()
	router.POST("/api/admin/update/system/upgrade", func(c *gin.Context) {
		c.Set("uuid", "admin-uuid")
		UpgradeSystem(c)
	})

	cases := []struct {
		err      error
		wantCode int
		wantText string
	}{
		{systemupdate.ErrSystemdUnavailable, http.StatusBadRequest, "systemd"},
		{systemupdate.ErrUpgradeInProgress, http.StatusConflict, "升级正在进行"},
		{systemupdate.ErrDiskSpace, http.StatusInsufficientStorage, "磁盘空间不足"},
		{systemupdate.ErrPermission, http.StatusForbidden, "权限不足"},
		{systemupdate.ErrSignature, http.StatusInternalServerError, "校验失败"},
	}
	for _, tc := range cases {
		systemUpdatePrepareFn = func(context.Context, string) (*systemupdate.UpgradeResult, error) {
			return nil, tc.err
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/admin/update/system/upgrade", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantText) {
			t.Fatalf("err=%v: code=%d want=%d body=%s wantText=%q", tc.err, w.Code, tc.wantCode, w.Body.String(), tc.wantText)
		}
	}
}
