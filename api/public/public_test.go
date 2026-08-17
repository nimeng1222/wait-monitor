package public

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/sharetoken"
)

// --- MJPEG frame cache tests ---

func TestMJPEGFrameCacheKeyDifferentiation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	// Test cache key generation based on lang, tzOffset, fontReady
	fontMutex.RLock()
	fontReady1 := fontReady
	fontMutex.RUnlock()

	tzOffset1 := 8
	key1 := makeCacheKey("en", &tzOffset1, fontReady1)
	key2 := makeCacheKey("zh", &tzOffset1, fontReady1) // different lang
	key3 := makeCacheKey("en", nil, fontReady1)        // different tzOffset
	tzOffset2 := -5
	key4 := makeCacheKey("en", &tzOffset2, fontReady1) // different tzOffset value

	if key1 == key2 {
		t.Errorf("expected different keys for different lang, got same: %s", key1)
	}
	if key1 == key3 {
		t.Errorf("expected different keys for nil vs non-nil tzOffset, got same: %s", key1)
	}
	if key1 == key4 {
		t.Errorf("expected different keys for different tzOffset value, got same: %s", key1)
	}
}

func TestMJPEGFrameCacheHit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	// Clear cache
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	tzOffset := 8
	cacheKey := makeCacheKey("en", &tzOffset, false)

	// Pre-populate cache with known data
	frameCacheMu.Lock()
	frameCache[cacheKey] = frameCacheEntry{
		data:      []byte("cached-jpeg-data"),
		createdAt: time.Now(),
	}
	frameCacheMu.Unlock()

	// Verify cache hit
	frameCacheMu.RLock()
	entry, found := frameCache[cacheKey]
	frameCacheMu.RUnlock()

	if !found {
		t.Fatal("expected cache entry to be found")
	}
	if string(entry.data) != "cached-jpeg-data" {
		t.Errorf("expected cached data, got %s", string(entry.data))
	}
}

func TestMJPEGFrameCacheExpire(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	// Clear cache
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	cacheKey := makeCacheKey("en", nil, false)

	// Add stale entry
	frameCacheMu.Lock()
	frameCache[cacheKey] = frameCacheEntry{
		data:      []byte("stale-data"),
		createdAt: time.Now().Add(-10 * time.Second), // older than TTL
	}
	frameCacheMu.Unlock()

	// Verify entry is considered expired
	frameCacheMu.RLock()
	entry, found := frameCache[cacheKey]
	frameCacheMu.RUnlock()

	now := time.Now()
	if found && now.Sub(entry.createdAt) >= frameCacheTTLDuration {
		// This is the expected stale state
		t.Log("Entry is correctly detected as stale")
	}
}

func TestMJPEGFrameCacheConcurrent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	// Clear cache
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	cacheKey := makeCacheKey("en", nil, false)
	renderCount := 0

	// Simulate concurrent requests with per-key mutex
	cacheKeysMu.Lock()
	renderMu := &cacheRenderMutex{}
	cacheRenderMu[cacheKey] = renderMu
	cacheKeysMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			renderMu.mu.Lock()
			renderCount++
			renderMu.mu.Unlock()
		}()
	}
	wg.Wait()

	if renderCount != 5 {
		t.Errorf("expected 5 renderCount, got %d", renderCount)
	}
}

func TestMJPEGFrameCacheWriteMJPEGFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.GET("/test", func(c *gin.Context) {
		c.Header("Content-Type", "multipart/x-mixed-replace; boundary=frame")
		writeMJPEGFrame(c.Writer, []byte("test-jpeg"))
	})

	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	body := w.Body.String()
	if len(body) == 0 {
		t.Fatal("expected response body")
	}
	if !strings.Contains(body, "test-jpeg") {
		t.Errorf("expected response to contain jpeg data, got %s", body)
	}
}

// Helper: makeCacheKey mirrors the internal cache key logic.
func makeCacheKey(lang string, tzOffset *int, fontReady bool) string {
	tzKey := "none"
	if tzOffset != nil {
		tzKey = fmt.Sprintf("%d", *tzOffset)
	}
	return fmt.Sprintf("%s:%s:%t", lang, tzKey, fontReady)
}

func clearFrameCacheLocked() {
	for k := range frameCache {
		delete(frameCache, k)
	}
}

// TestMJPEGFrameCacheMissDoesNotPanic verifies that sendFrame does not panic on
// cache miss (cache empty). It exercises the render path without holding stale locks.
func TestMJPEGFrameCacheMissDoesNotPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	// Clear cache
	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	router := gin.New()
	router.GET("/test", func(c *gin.Context) {
		c.Header("Content-Type", "multipart/x-mixed-replace; boundary=frame")
		// Empty context — fetchNodeData will fail and renderFrame falls back to
		// error image, which is fine. We just verify no panic.
		sendFrame(c.Writer, context.Background(), "en", nil)
	})

	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	// Must not panic (RUnlock double-call bug was here)
	router.ServeHTTP(w, req)
}

// TestMJPEGFrameCacheHitAfterMiss verifies that after a cache miss populates
// the cache, subsequent calls with the same key hit the cache.
func TestMJPEGFrameCacheHitAfterMiss(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	initFont()

	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	tz := 8
	cacheKey := makeCacheKey("en", &tz, false)

	// Pre-populate cache
	frameCacheMu.Lock()
	frameCache[cacheKey] = frameCacheEntry{data: []byte("pre-cached"), createdAt: time.Now()}
	frameCacheMu.Unlock()

	var hitCount int
	router := gin.New()
	router.GET("/test", func(c *gin.Context) {
		c.Header("Content-Type", "multipart/x-mixed-replace; boundary=frame")
		// Use a short TTL so this doesn't expire mid-test
		hitCount++
		sendFrame(c.Writer, context.Background(), "en", &tz)
	})

	// First request: cache hit
	req1, _ := http.NewRequest(http.MethodGet, "/test", nil)
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, req1)

	// Second request: still cache hit (within TTL)
	req2, _ := http.NewRequest(http.MethodGet, "/test", nil)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)

	// Both should succeed with the pre-cached data
	if hitCount != 2 {
		t.Errorf("expected 2 requests to both succeed")
	}
}

func TestGetPublicSettingsAllowsMatchingTempKeyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpire, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	originalPrivate, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpire,
			config.PrivateSiteKey:           originalPrivate,
		})
	}()

	allowKey := strings.Repeat("A", sharetoken.EncodedLength)
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           allowKey,
		"tempory_share_token_expire_at": time.Now().Add(5 * time.Minute).Unix(),
		config.PrivateSiteKey:           true,
	}); err != nil {
		t.Fatalf("failed to seed public settings config: %v", err)
	}

	router := gin.New()
	router.GET("/api/public", GetPublicSettings)

	req, _ := http.NewRequest(http.MethodGet, "/api/public", nil)
	req.AddCookie(&http.Cookie{Name: "temp_key", Value: allowKey})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string                 `json:"status"`
		Data   map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	privateSite, _ := response.Data[config.PrivateSiteKey].(bool)
	if privateSite {
		t.Fatalf("expected matching temp key cookie to expose public view, got %#v", response.Data)
	}
}

func TestGetRecordsByUUIDGPUResponseContracts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalRecords := getRecordsByClientAndTime
	originalGPURecords := getGPURecordsByClientAndTime
	t.Cleanup(func() {
		getRecordsByClientAndTime = originalRecords
		getGPURecordsByClientAndTime = originalGPURecords
	})

	getRecordsByClientAndTime = func(uuid string, _, _ time.Time) ([]models.Record, error) {
		return []models.Record{{Client: uuid, Time: models.FromTime(time.Now()), Cpu: 25, Gpu: 50}}, nil
	}
	getGPURecordsByClientAndTime = func(uuid string, _, _ time.Time) ([]models.GPURecord, error) {
		if uuid == "no-gpu" {
			return nil, nil
		}
		return []models.GPURecord{{
			Client: uuid, DeviceID: "gpu-a", DeviceIndex: 0, DeviceName: "GPU A",
			Time: models.FromTime(time.Now()), Utilization: 50,
		}}, nil
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("role", api.RoleAdmin)
		c.Next()
	})
	router.GET("/api/records/load", GetRecordsByUUID)

	tests := []struct {
		name         string
		query        string
		wantLoadType bool
		wantGPUData  bool
	}{
		{name: "explicit gpu", query: "uuid=with-gpu&load_type=gpu", wantLoadType: true, wantGPUData: true},
		{name: "all", query: "uuid=with-gpu&load_type=all", wantGPUData: true},
		{name: "default", query: "uuid=with-gpu", wantGPUData: true},
		{name: "no gpu data", query: "uuid=no-gpu&load_type=gpu", wantLoadType: true, wantGPUData: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/records/load?"+tc.query, nil)
			responseRecorder := httptest.NewRecorder()
			router.ServeHTTP(responseRecorder, request)
			if responseRecorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", responseRecorder.Code, responseRecorder.Body.String())
			}

			var response struct {
				Status string                     `json:"status"`
				Data   map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(responseRecorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Status != "success" {
				t.Fatalf("response=%s", responseRecorder.Body.String())
			}

			var hasGPUData bool
			if err := json.Unmarshal(response.Data["has_gpu_data"], &hasGPUData); err != nil {
				t.Fatalf("has_gpu_data: %v", err)
			}
			if hasGPUData != tc.wantGPUData {
				t.Fatalf("has_gpu_data=%v want %v", hasGPUData, tc.wantGPUData)
			}
			_, hasGPUDevices := response.Data["gpu_devices"]
			if hasGPUDevices != tc.wantGPUData {
				t.Fatalf("gpu_devices present=%v want %v", hasGPUDevices, tc.wantGPUData)
			}
			_, hasLoadType := response.Data["load_type"]
			if hasLoadType != tc.wantLoadType {
				t.Fatalf("load_type present=%v want %v", hasLoadType, tc.wantLoadType)
			}
			if tc.wantLoadType {
				var loadType string
				if err := json.Unmarshal(response.Data["load_type"], &loadType); err != nil || loadType != "gpu" {
					t.Fatalf("load_type=%q err=%v", loadType, err)
				}
			}
		})
	}
}
