package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestExtractClientTokenPrefersAuthorizationHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowLegacy := allowLegacyClientTokenTransport
	defer func() {
		allowLegacyClientTokenTransport = originalAllowLegacy
	}()

	allowLegacyClientTokenTransport = func() bool { return false }

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodPost, "/api/clients/report?token=query-token", bytes.NewBufferString(`{"token":"body-token"}`))
	req.Header.Set("Authorization", "Token header-token")
	req.Header.Set("Content-Type", "application/json")
	c.Request = req

	token, source := extractClientToken(c)
	if token != "header-token" {
		t.Fatalf("expected header token to win, got %q", token)
	}
	if source != clientTokenSourceHeader {
		t.Fatalf("expected header token source, got %q", source)
	}
}

func TestExtractClientTokenBlocksLegacyTransportsByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowLegacy := allowLegacyClientTokenTransport
	defer func() {
		allowLegacyClientTokenTransport = originalAllowLegacy
	}()

	allowLegacyClientTokenTransport = func() bool { return false }

	queryWriter := httptest.NewRecorder()
	queryContext, _ := gin.CreateTestContext(queryWriter)
	queryRequest, _ := http.NewRequest(http.MethodGet, "/api/clients/report?token=query-token", nil)
	queryContext.Request = queryRequest

	token, source := extractClientToken(queryContext)
	if token != "" || source != clientTokenSourceNone {
		t.Fatalf("expected query token to be ignored by default, got token=%q source=%q", token, source)
	}

	bodyWriter := httptest.NewRecorder()
	bodyContext, _ := gin.CreateTestContext(bodyWriter)
	bodyRequest, _ := http.NewRequest(http.MethodPost, "/api/clients/report", bytes.NewBufferString(`{"token":"body-token"}`))
	bodyRequest.Header.Set("Content-Type", "application/json")
	bodyContext.Request = bodyRequest

	token, source = extractClientToken(bodyContext)
	if token != "" || source != clientTokenSourceNone {
		t.Fatalf("expected body token to be ignored by default, got token=%q source=%q", token, source)
	}
}

func TestExtractClientTokenAllowsLegacyTransportsWhenEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowLegacy := allowLegacyClientTokenTransport
	defer func() {
		allowLegacyClientTokenTransport = originalAllowLegacy
	}()

	allowLegacyClientTokenTransport = func() bool { return true }

	queryWriter := httptest.NewRecorder()
	queryContext, _ := gin.CreateTestContext(queryWriter)
	queryRequest, _ := http.NewRequest(http.MethodGet, "/api/clients/report?token=query-token", nil)
	queryContext.Request = queryRequest

	token, source := extractClientToken(queryContext)
	if token != "query-token" || source != clientTokenSourceQuery {
		t.Fatalf("expected query token to be accepted when enabled, got token=%q source=%q", token, source)
	}

	bodyWriter := httptest.NewRecorder()
	bodyContext, _ := gin.CreateTestContext(bodyWriter)
	bodyRequest, _ := http.NewRequest(http.MethodPost, "/api/clients/report", bytes.NewBufferString(`{"token":"body-token"}`))
	bodyRequest.Header.Set("Content-Type", "application/json")
	bodyContext.Request = bodyRequest

	token, source = extractClientToken(bodyContext)
	if token != "body-token" || source != clientTokenSourceBody {
		t.Fatalf("expected body token to be accepted when enabled, got token=%q source=%q", token, source)
	}
}

func TestExtractClientTokenRejectsLegacyTransportOutsideCompatPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalAllowLegacy := allowLegacyClientTokenTransport
	defer func() {
		allowLegacyClientTokenTransport = originalAllowLegacy
	}()

	allowLegacyClientTokenTransport = func() bool { return true }

	queryWriter := httptest.NewRecorder()
	queryContext, _ := gin.CreateTestContext(queryWriter)
	queryRequest, _ := http.NewRequest(http.MethodPost, "/api/clients/task/result?token=query-token", bytes.NewBufferString(`{"token":"body-token"}`))
	queryRequest.Header.Set("Content-Type", "application/json")
	queryContext.Request = queryRequest

	token, source := extractClientToken(queryContext)
	if token != "" || source != clientTokenSourceNone {
		t.Fatalf("expected legacy transports to be rejected on unsupported paths, got token=%q source=%q", token, source)
	}
}

func TestIdentityMiddlewareAcceptsPlaintextClientTokensAndRejectsStoredDigest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()

	clientUUID, plainToken, err := clients.CreateClient()
	if err != nil {
		t.Fatalf("failed to create hashed-token client: %v", err)
	}
	var stored models.Client
	if err := db.Select("uuid, token").First(&stored, "uuid = ?", clientUUID).Error; err != nil {
		t.Fatalf("failed to load stored client token: %v", err)
	}
	if stored.Token == plainToken {
		t.Fatal("test fixture did not store a token digest")
	}

	legacyUUID := "legacy-token-client-" + clientUUID
	legacyToken := "legacy-plain-token-" + clientUUID
	if err := db.Create(&models.Client{UUID: legacyUUID, Name: "legacy", Token: legacyToken}).Error; err != nil {
		t.Fatalf("failed to create legacy plaintext client: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Delete(&models.Client{}, "uuid IN ?", []string{clientUUID, legacyUUID}).Error
	})

	router := gin.New()
	router.Use(IdentityMiddleware())
	router.GET("/identity", func(c *gin.Context) {
		c.String(http.StatusOK, GetRole(c))
	})
	requestRole := func(token string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/identity", nil)
		req.Header.Set("Authorization", "Token "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("identity request returned %d", w.Code)
		}
		return w.Body.String()
	}

	if role := requestRole(plainToken); role != RoleClient {
		t.Fatalf("expected plaintext token against hashed storage to authenticate, got role %q", role)
	}
	if role := requestRole(legacyToken); role != RoleClient {
		t.Fatalf("expected plaintext token against legacy storage to authenticate, got role %q", role)
	}
	if role := requestRole(stored.Token); role != RoleGuest {
		t.Fatalf("stored digest authenticated via HTTP (pass-the-hash), got role %q", role)
	}
}

func TestIdentityMiddlewareMigratesLegacyAPIKeyAndAcceptsHashedValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	originalAPIKey, _ := config.GetAs[string](config.ApiKeyKey, "")
	originalAPIKeyHash, _ := config.GetAs[string](config.ApiKeyHashKey, "")
	defer func() {
		_ = config.SetMany(map[string]any{
			config.ApiKeyKey:     originalAPIKey,
			config.ApiKeyHashKey: originalAPIKeyHash,
		})
	}()

	legacyAPIKey := "legacy-api-key-123456"
	if err := config.SetMany(map[string]any{
		config.ApiKeyKey:     legacyAPIKey,
		config.ApiKeyHashKey: "",
	}); err != nil {
		t.Fatalf("failed to seed legacy api key config: %v", err)
	}

	router := gin.New()
	router.Use(IdentityMiddleware())
	router.GET("/protected", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"role":    GetRole(c),
			"uuid":    c.GetString("uuid"),
			"api_key": c.GetString("api_key"),
		})
	})

	requestOnce := func() map[string]any {
		req, _ := http.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+legacyAPIKey)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		return response
	}

	first := requestOnce()
	if first["role"] != RoleAdmin {
		t.Fatalf("expected api key request to be treated as admin, got %#v", first)
	}
	if first["api_key"] != legacyAPIKey {
		t.Fatalf("expected api key to be attached to context, got %#v", first)
	}

	storedLegacy, _ := config.GetAs[string](config.ApiKeyKey, "")
	storedHash, _ := config.GetAs[string](config.ApiKeyHashKey, "")
	if storedLegacy != "" {
		t.Fatalf("expected legacy api key to be cleared after migration, got %q", storedLegacy)
	}
	if !config.IsAPIKeyHash(storedHash) {
		t.Fatalf("expected api key hash to be persisted, got %q", storedHash)
	}

	second := requestOnce()
	if second["role"] != RoleAdmin {
		t.Fatalf("expected hashed api key auth to keep working, got %#v", second)
	}
}

// TestValidateAPIKeyHeaderRejectsWhenStorageErrorsDuringMigration 验证 review B1
// 的 fail-closed 修复：ValidateAPIKey 在迁移写库失败时返回 (valid=true, err)，
// validateAPIKeyHeader 必须拒绝请求，不能按 valid 放行（构成 fail-open）。
func TestValidateAPIKeyHeaderRejectsWhenStorageErrorsDuringMigration(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalValidate := validateAPIKeyFunc
	defer func() { validateAPIKeyFunc = originalValidate }()

	validateAPIKeyFunc = func(candidate string) (bool, bool, error) {
		// 模拟迁移写库失败：ValidateAPIKey 在 config.StoreAPIKey 失败时
		// 返回 (valid=true, migrated=false, err) —— 密码已比对成功但持久化失败。
		return true, false, errors.New("simulated storage failure during migration")
	}

	// validateAPIKeyHeader 是被测函数（不依赖 gin context）。
	_, ok := validateAPIKeyHeader("Bearer some-api-key-123456")
	if ok {
		t.Fatal("expected request to be rejected when ValidateAPIKey returns (true, err), got accepted (fail-open)")
	}
}

// TestValidateAPIKeyHeaderAcceptsWhenNoStorageError 验证正常路径未被破坏：
// ValidateAPIKey 返回 (valid=true, migrated=true, err=nil) 时请求放行。
func TestValidateAPIKeyHeaderAcceptsWhenNoStorageError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalValidate := validateAPIKeyFunc
	defer func() { validateAPIKeyFunc = originalValidate }()

	validateAPIKeyFunc = func(candidate string) (bool, bool, error) {
		return true, true, nil
	}

	value, ok := validateAPIKeyHeader("Bearer some-api-key-123456")
	if !ok {
		t.Fatal("expected request to be accepted on clean validation")
	}
	if value != "some-api-key-123456" {
		t.Fatalf("expected api key echoed back, got %q", value)
	}
}

// TestDeriveAPIKeyAuditUUID 验证 API Key 审计 UUID 派生（review-2026-07-21 N4）
func TestDeriveAPIKeyAuditUUID(t *testing.T) {
	// 同一 key 应派生相同 UUID（稳定性）
	uuid1 := DeriveAPIKeyAuditUUID("my-secret-api-key-12345")
	uuid2 := DeriveAPIKeyAuditUUID("my-secret-api-key-12345")
	if uuid1 != uuid2 {
		t.Fatalf("same api key should derive same uuid: %q vs %q", uuid1, uuid2)
	}

	// 不同 key 应派生不同 UUID（可区分）
	uuid3 := DeriveAPIKeyAuditUUID("another-api-key-67890")
	if uuid1 == uuid3 {
		t.Fatal("different api keys should derive different uuids")
	}

	// UUID 应符合格式（8-4-4-4-12）
	if len(uuid1) != 36 || uuid1[8] != '-' || uuid1[13] != '-' || uuid1[18] != '-' || uuid1[23] != '-' {
		t.Fatalf("derived uuid %q does not match UUID format", uuid1)
	}

	// 不应是旧的共享零 UUID
	if uuid1 == "00000000-0000-0000-0000-000000000000" {
		t.Fatal("derived uuid should not be the legacy shared zero uuid")
	}

	// 空格应被归一化（trim）
	uuid4 := DeriveAPIKeyAuditUUID("  my-secret-api-key-12345  ")
	if uuid4 != uuid1 {
		t.Fatalf("whitespace-padded key should derive same uuid after trim")
	}
}

// TestRequireAPIKeyPolicyBlocksHighRiskRoutesAndHonorsReadOnlyScope verifies review-2026-11-30 D1.
func TestRequireAPIKeyPolicyBlocksHighRiskRoutesAndHonorsReadOnlyScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	origScope, _ := config.GetAs[string](APIKeyScopeKey, APIKeyScopeFull)
	t.Cleanup(func() { _ = config.Set(APIKeyScopeKey, origScope) })

	router := gin.New()
	router.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Auth") == "apikey" {
			c.Set("role", RoleAdmin)
			c.Set("api_key", "test-key")
		} else {
			c.Set("role", RoleAdmin)
			c.Set("session", "test-session")
		}
		c.Next()
	})
	adminGroup := router.Group("/api/admin", RequireAPIKeyPolicy())
	adminGroup.POST("/upload/backup", func(c *gin.Context) { c.Status(http.StatusOK) })
	adminGroup.POST("/settings/message-sender", func(c *gin.Context) { c.Status(http.StatusOK) })
	adminGroup.POST("/settings/oidc", func(c *gin.Context) { c.Status(http.StatusOK) })
	adminGroup.GET("/client/list", func(c *gin.Context) { c.Status(http.StatusOK) })
	adminGroup.POST("/client/add", func(c *gin.Context) { c.Status(http.StatusOK) })

	doReq := func(method, path, auth string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Test-Auth", auth)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}

	// Default full scope: high-risk routes still blocked for API key, allowed for session.
	_ = config.Set(APIKeyScopeKey, APIKeyScopeFull)
	for _, p := range []string{"/api/admin/upload/backup", "/api/admin/settings/message-sender", "/api/admin/settings/oidc"} {
		if code := doReq(http.MethodPost, p, "apikey"); code != http.StatusForbidden {
			t.Fatalf("API key allowed on high-risk route %s: got %d, want 403", p, code)
		}
		if code := doReq(http.MethodPost, p, "session"); code != http.StatusOK {
			t.Fatalf("interactive session blocked on %s: got %d, want 200", p, code)
		}
	}
	if code := doReq(http.MethodPost, "/api/admin/client/add", "apikey"); code != http.StatusOK {
		t.Fatalf("full-scope API key should still allow ordinary mutations, got %d", code)
	}

	// Read-only scope: GET allowed, POST rejected with 403 for API key.
	_ = config.Set(APIKeyScopeKey, APIKeyScopeReadOnly)
	if code := doReq(http.MethodGet, "/api/admin/client/list", "apikey"); code != http.StatusOK {
		t.Fatalf("readonly API key should allow GET, got %d", code)
	}
	if code := doReq(http.MethodPost, "/api/admin/client/add", "apikey"); code != http.StatusForbidden {
		t.Fatalf("readonly API key should reject POST, got %d", code)
	}
	if code := doReq(http.MethodPost, "/api/admin/client/add", "session"); code != http.StatusOK {
		t.Fatalf("interactive session must not be restricted by api_key_scope, got %d", code)
	}
}

func TestRequireAPIKeyPolicyExpandedHighRiskRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	origScope, _ := config.GetAs[string](APIKeyScopeKey, APIKeyScopeFull)
	t.Cleanup(func() { _ = config.Set(APIKeyScopeKey, origScope) })

	blockedWrites := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/admin/upload/backup"},
		{http.MethodPost, "/api/admin/settings/"},
		{http.MethodPost, "/api/admin/settings/oidc"},
		{http.MethodPost, "/api/admin/settings/message-sender"},
		{http.MethodPost, "/api/admin/settings/share-token"},
		{http.MethodDelete, "/api/admin/settings/share-token"},
		{http.MethodPost, "/api/admin/theme/set"},
		{http.MethodPut, "/api/admin/theme/upload"},
		{http.MethodPost, "/api/admin/update/user"},
		{http.MethodPost, "/api/admin/update/favicon"},
		{http.MethodPut, "/api/admin/update/favicon"},
		{http.MethodPost, "/api/admin/2fa/generate"},
		{http.MethodPost, "/api/admin/2fa/enable"},
		{http.MethodPost, "/api/admin/oauth2/bind"},
		{http.MethodPost, "/api/admin/session/remove"},
	}
	blockedReads := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/admin/download/backup"},
		{http.MethodHead, "/api/admin/download/backup"},
		{http.MethodGet, "/api/admin/download/export"},
		{http.MethodGet, "/api/admin/session/get"},
		{http.MethodGet, "/api/admin/settings/oidc"},
		{http.MethodGet, "/api/admin/settings/message-sender"},
	}

	for _, tc := range blockedWrites {
		if !isHighRiskAPIKeyRoute(tc.method, tc.path) {
			t.Fatalf("expected %s %s to be blocked for API keys", tc.method, tc.path)
		}
	}
	for _, tc := range blockedReads {
		if !isHighRiskAPIKeyRoute(tc.method, tc.path) {
			t.Fatalf("expected %s %s to be blocked for API keys", tc.method, tc.path)
		}
	}
	if isHighRiskAPIKeyRoute(http.MethodGet, "/api/admin/client/list") {
		t.Fatal("GET /api/admin/client/list should remain allowed for API keys")
	}
	if isHighRiskAPIKeyRoute(http.MethodGet, "/api/admin/theme/list") {
		t.Fatal("GET /api/admin/theme/list should remain allowed for API keys")
	}
}

func TestIdentityMiddlewareRateLimitsFailedAPIKeysAndResetsOnValid(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()
	apiKeyAuthLimiter.ResetForTests()
	t.Cleanup(apiKeyAuthLimiter.ResetForTests)

	origValidate := validateAPIKeyFunc
	t.Cleanup(func() { validateAPIKeyFunc = origValidate })
	const validKey = "valid-super-secret-api-key-0123456789abcdef"
	validateAPIKeyFunc = func(candidate string) (bool, bool, error) {
		return candidate == validKey, false, nil
	}

	router := gin.New()
	router.Use(IdentityMiddleware())
	router.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, GetRole(c))
	})

	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "198.51.100.77:1234"
		req.Header.Set("Authorization", "Bearer wrong-key")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != RoleGuest {
			t.Fatalf("attempt %d: expected guest 200 before limit, got %d %q", i+1, w.Code, w.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.RemoteAddr = "198.51.100.77:1234"
	req.Header.Set("Authorization", "Bearer wrong-key")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 21st failed API key attempt, got %d", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on rate-limited API key response")
	}

	// Valid key from a clean IP resets counter across repeated calls.
	for i := 0; i < 25; i++ {
		vreq := httptest.NewRequest(http.MethodGet, "/test", nil)
		vreq.RemoteAddr = "198.51.100.78:1234"
		vreq.Header.Set("Authorization", "Bearer "+validKey)
		vw := httptest.NewRecorder()
		router.ServeHTTP(vw, vreq)
		if vw.Code != http.StatusOK || vw.Body.String() != RoleAdmin {
			t.Fatalf("valid attempt %d: expected admin 200, got %d %q", i+1, vw.Code, vw.Body.String())
		}
	}
}

func TestRotateCSRFCookieAlwaysIssuesFreshToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/rotate", func(c *gin.Context) {
		if err := RotateCSRFCookie(c); err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/rotate", nil)
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "pre-auth-fixed-token"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var rotated *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			rotated = cookie
		}
	}
	if rotated == nil || rotated.Value == "" || rotated.Value == "pre-auth-fixed-token" {
		t.Fatalf("expected fresh rotated CSRF token, got %#v", rotated)
	}
}
