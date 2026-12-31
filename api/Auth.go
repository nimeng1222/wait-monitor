package api

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/ratelimit"
	"github.com/wait/wait/utils/sharetoken"
	"gorm.io/gorm"
)

const (
	RoleAdmin  = "admin"
	RoleClient = "client"
	RoleGuest  = "guest"

	// APIKeyScopeKey optionally restricts the panel API key to read-only admin
	// operations ("readonly") instead of the backwards-compatible default ("full").
	// review-2026-11-30 D1
	APIKeyScopeKey      = "api_key_scope"
	APIKeyScopeFull     = "full"
	APIKeyScopeReadOnly = "readonly"
)

type clientTokenSource string

const (
	clientTokenSourceNone   clientTokenSource = ""
	clientTokenSourceHeader clientTokenSource = "header"
	clientTokenSourceQuery  clientTokenSource = "query"
	clientTokenSourceBody   clientTokenSource = "body"
)

var allowLegacyClientTokenTransport = func() bool {
	return strings.EqualFold(os.Getenv("WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT"), "true")
}

// LegacyClientTokenTransportEnabled reports whether legacy query/body client
// token transport is enabled (used for startup [DANGER] warning logging).
// review-2026-11-30 P3
func LegacyClientTokenTransportEnabled() bool {
	return allowLegacyClientTokenTransport()
}

func legacyClientTokenTransportAllowedForPath(path string) bool {
	switch path {
	case "/api/clients/report", "/api/clients/uploadBasicInfo":
		return true
	default:
		return false
	}
}

// apiKeyAuthLimiter rate-limits failed API key attempts per IP (review-2026-12-10 M-H3).
// Valid API key authentication resets the caller's counter.
var apiKeyAuthLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(20),
	ratelimit.WithWindow(time.Minute),
)

// IdentityMiddleware 统一身份识别中间件，在路由栈最外层运行。
// 负责识别当前请求者身份（Admin / Client / Guest），并写入 Context。
func IdentityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1. API Key 认证
		// /api/clients/register uses Authorization: Bearer <auto_discovery_key>, not
		// the panel API key, and is guarded by its own registerLimiter.
		apiKeyHeader := c.GetHeader("Authorization")
		if _, hasBearer := extractBearerAPIKey(apiKeyHeader); hasBearer && c.Request.URL.Path != "/api/clients/register" {
			clientIP := c.ClientIP()
			if allowed, retryAfter := apiKeyAuthLimiter.Allow(clientIP); !allowed {
				seconds := int((retryAfter + time.Second - 1) / time.Second)
				if seconds < 1 {
					seconds = 1
				}
				c.Header("Retry-After", strconv.Itoa(seconds))
				auditlog.Log(clientIP, "", fmt.Sprintf("api key authentication rate limited: %s %s", c.Request.Method, c.Request.URL.Path), "auth")
				RespondError(c, http.StatusTooManyRequests, "Too many API key authentication attempts, please retry later")
				c.Abort()
				return
			}
			if apiKeyValue, ok := validateAPIKeyHeader(apiKeyHeader); ok {
				apiKeyAuthLimiter.Reset(clientIP)
				// 基于已验证 API Key 的 SHA-256 派生稳定审计 UUID（review-2026-07-21 N4）。
				// 这样审计日志能区分 API Key 请求与用户会话请求；未来多 key 场景也能区分不同 key。
				// 不暴露原始 key，仅用哈希前 16 字节格式化为 UUID。
				apiKeyUUID := DeriveAPIKeyAuditUUID(apiKeyValue)
				c.Set("role", RoleAdmin)
				c.Set("api_key", apiKeyValue)
				c.Set("uuid", apiKeyUUID)
				auditlog.Log(clientIP, apiKeyUUID, fmt.Sprintf("authenticated via api key: %s %s", c.Request.Method, c.Request.URL.Path), "auth")
				c.Next()
				return
			}
			auditlog.Log(clientIP, "", fmt.Sprintf("failed api key authentication: %s %s", c.Request.Method, c.Request.URL.Path), "auth")
		}

		// 2. Session 认证
		session, err := c.Cookie("session_token")
		if err == nil && session != "" {
			uuid, err := accounts.GetSession(session)
			if err == nil {
				c.Set("role", RoleAdmin)
				c.Set("session", session)
				c.Set("uuid", uuid)
				// 异步批写（review High）：原同步 UpdateLatest 每请求一次 UPDATE，
				// 挤在 SQLite 单写者连接上。改为入队由 latest_worker 批量落库。
				accounts.EnqueueUpdateLatest(session, c.Request.UserAgent(), c.ClientIP())
				c.Next()
				return
			}
		}

		// 3. Client Token 认证
		token, tokenSource := extractClientToken(c)
		if token != "" {
			uuid, err := checkTokenAndGetUUID(token)
			if err == nil && uuid != "" {
				if tokenSource != clientTokenSourceHeader {
					logutil.Warn("AUTH", "legacy client token transport used",
						slog.String("source", string(tokenSource)),
						slog.String("client_uuid", uuid),
						slog.String("path", c.Request.URL.Path),
					)
				}
				c.Set("role", RoleClient)
				c.Set("client_uuid", uuid)
				c.Next()
				return
			}
		}

		// 4. 未识别身份，标记为访客
		c.Set("role", RoleGuest)
		c.Next()
	}
}

// RequireRole 声明式权限校验中间件，仅允许指定角色通过。
func RequireRole(allowedRoles ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		current := GetRole(c)
		for _, role := range allowedRoles {
			if current == role {
				c.Next()
				return
			}
		}
		RespondError(c, http.StatusUnauthorized, "Unauthorized.")
		c.Abort()
	}
}

// GetRole 获取当前请求的角色
func GetRole(c *gin.Context) string {
	role, exists := c.Get("role")
	if !exists {
		return RoleGuest
	}
	if s, ok := role.(string); ok {
		return s
	}
	return RoleGuest
}

// RequireAPIKeyPolicy enforces defense-in-depth restrictions on API-key-authenticated
// admin requests (review-2026-11-30 D1):
//  1. High-risk host/auth-impacting routes (backup restore upload, message-sender
//     configuration, and OIDC configuration) always require an interactive admin
//     session rather than a static API key.
//  2. When api_key_scope="readonly", API keys are restricted to GET/HEAD requests.
func RequireAPIKeyPolicy() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !IsAPIKeyRequest(c) {
			c.Next()
			return
		}
		if isHighRiskAPIKeyRoute(c.Request.Method, c.Request.URL.Path) {
			RespondError(c, http.StatusForbidden, "This operation requires an interactive administrator session, not an API key")
			c.Abort()
			return
		}
		scope, err := config.GetAs[string](APIKeyScopeKey, APIKeyScopeFull)
		if err != nil {
			RespondErrorInternal(c, http.StatusInternalServerError, "Failed to read API key policy", err)
			c.Abort()
			return
		}
		if strings.EqualFold(strings.TrimSpace(scope), APIKeyScopeReadOnly) {
			if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
				RespondError(c, http.StatusForbidden, "API key is restricted to read-only operations")
				c.Abort()
				return
			}
		}
		c.Next()
	}
}

func isHighRiskAPIKeyRoute(method, rawPath string) bool {
	// Normalize dot segments and duplicate/trailing slashes before matching.
	// review-2026-12-10 M-H1/M-H2
	clean := strings.TrimRight(path.Clean("/"+strings.TrimSpace(rawPath)), "/")

	switch method {
	case http.MethodGet, http.MethodHead:
		switch clean {
		case "/api/admin/download/backup",
			"/api/admin/download/export",
			"/api/admin/session/get",
			"/api/admin/settings/oidc",
			"/api/admin/settings/message-sender":
			return true
		default:
			return false
		}
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		switch clean {
		case "/api/admin/upload/backup",
			"/api/admin/settings",
			"/api/admin/theme",
			"/api/admin/update/user",
			"/api/admin/update/favicon",
			"/api/admin/update/system/upgrade",
			"/api/admin/2fa",
			"/api/admin/oauth2",
			"/api/admin/session":
			return true
		}
		for _, prefix := range []string{
			"/api/admin/settings/",
			"/api/admin/theme/",
			"/api/admin/2fa/",
			"/api/admin/oauth2/",
			"/api/admin/session/",
		} {
			if strings.HasPrefix(clean, prefix) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// --- 私有站点访问控制 ---

// review-2026-11-30 P2-3: split exact vs prefix allowlists and remove
// "/api/public/incidents/summary" so private-site mode protects incident summaries
// and future "/api/public/*" subpaths cannot accidentally bypass private_site=true.
var publicExactPaths = map[string]struct{}{
	"/ping":                 {},
	"/api/public":           {},
	"/api/login":            {},
	"/api/me":               {},
	"/api/oauth":            {},
	"/api/oauth_callback":   {},
	"/api/oauth/2fa":        {},
	"/api/oauth/2fa/cancel": {},
	"/api/version":          {},
}

var publicPaths = []string{
	"/api/admin",    // 由 RequireRole 处理
	"/api/clients/", // 由 RequireRole 处理
}

func isPublicPath(path string) bool {
	if _, ok := publicExactPaths[path]; ok {
		return true
	}
	for _, p := range publicPaths {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// tempKeyCookieLimiter rate-limits failed temp_key cookie attempts per IP
// (review-2026-11-30 P3). Valid cookies reset the caller's failure counter.
var tempKeyCookieLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(10),
	ratelimit.WithWindow(time.Minute),
)

// PrivateSiteMiddleware 私有站点访问控制。
// 依赖 IdentityMiddleware 已设置的 role；私有仪表盘只允许管理员或有效分享凭据。
func PrivateSiteMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Agent 凭据只授权上报与自身任务，不能解锁私有仪表盘。
		// 公开模式的字段与展示保持不变。review-2026-10-24 S01
		if GetRole(c) == RoleAdmin {
			c.Next()
			return
		}

		path := c.Request.URL.Path

		// 公开路径直接放行
		if isPublicPath(path) {
			c.Next()
			return
		}

		// 非 API 路径直接放行（静态资源等）
		if !strings.HasPrefix(path, "/api") {
			c.Next()
			return
		}

		// 非私有站点直接放行
		privateSite, err := config.GetAs[bool](config.PrivateSiteKey, false)
		if err != nil {
			RespondError(c, http.StatusInternalServerError, "Failed to get configuration.")
			c.Abort()
			return
		}
		if !privateSite {
			c.Next()
			return
		}

		// 临时访问许可
		allowed, retryAfter := checkTempAccess(c)
		if retryAfter > 0 {
			seconds := int((retryAfter + time.Second - 1) / time.Second)
			if seconds < 1 {
				seconds = 1
			}
			c.Header("Retry-After", strconv.Itoa(seconds))
			RespondError(c, http.StatusTooManyRequests, "Too many temporary share attempts, please retry later")
			c.Abort()
			return
		}
		if allowed {
			c.Next()
			return
		}

		RespondError(c, http.StatusUnauthorized, "Private site is enabled, please login first.")
		c.Abort()
	}
}

// ValidateTempKeyCookie validates the caller's temp_key cookie against the
// configured temporary share token using tempKeyCookieLimiter (rate-limiting
// failed attempts per IP and resetting on success). review-2026-12-10 M-M5
func ValidateTempKeyCookie(c *gin.Context) bool {
	allowed, _ := checkTempAccess(c)
	return allowed
}

func hasTempAccess(c *gin.Context) bool {
	return ValidateTempKeyCookie(c)
}

func checkTempAccess(c *gin.Context) (bool, time.Duration) {
	tempKey, err := c.Cookie("temp_key")
	if err != nil || tempKey == "" {
		return false, 0
	}
	clientIP := c.ClientIP()
	if permitted, retryAfter := tempKeyCookieLimiter.Allow(clientIP); !permitted {
		auditlog.Log(clientIP, "", "temporary share cookie verification rate limited", "auth")
		return false, retryAfter
	}
	expireAt, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	if err != nil {
		return false, 0
	}
	allowKey, err := config.GetAs[string]("tempory_share_token", "")
	if err != nil {
		return false, 0
	}
	// 存储值可能是哈希（新格式）或历史明文令牌，MatchesStored 两者都兼容。
	// review-2026-10-25 D3
	if !sharetoken.MatchesStored(tempKey, allowKey) {
		return false, 0
	}
	if expireAt <= time.Now().Unix() {
		return false, 0
	}
	tempKeyCookieLimiter.Reset(clientIP)
	return true, 0
}

func extractClientToken(c *gin.Context) (string, clientTokenSource) {
	// 优先从 Authorization 头提取 client token（Token 前缀，区别于 API Key 的 Bearer 前缀）
	authHeader := c.GetHeader("Authorization")
	if strings.HasPrefix(authHeader, "Token ") {
		return authHeader[6:], clientTokenSourceHeader
	}

	if !allowLegacyClientTokenTransport() {
		return "", clientTokenSourceNone
	}
	if !legacyClientTokenTransportAllowedForPath(c.Request.URL.Path) {
		return "", clientTokenSourceNone
	}

	// 向后兼容：从 query 参数提取 token（旧版 agent 仍使用此方式）
	token := c.Query("token")
	if token != "" {
		return token, clientTokenSourceQuery
	}

	if c.Request.Method != http.MethodGet {
		ApplyRequestBodyLimit(c, defaultRequestBodyLimitBytes)
		bodyBytes, err := io.ReadAll(c.Request.Body)
		if err != nil {
			return "", clientTokenSourceNone
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))

		var bodyMap map[string]interface{}
		if len(bodyBytes) > 0 {
			if err := json.Unmarshal(bodyBytes, &bodyMap); err == nil {
				if tokenVal, exists := bodyMap["token"]; exists {
					if str, ok := tokenVal.(string); ok && str != "" {
						return str, clientTokenSourceBody
					}
				}
			}
		}
	}

	return "", clientTokenSourceNone
}

func checkTokenAndGetUUID(token string) (string, error) {
	uuid, err := clients.GetClientUUIDByToken(token)

	if err == sql.ErrNoRows {
		return "", nil
	}
	if err == gorm.ErrRecordNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return uuid, nil
}

// RevalidateClientIdentity closes the authentication-to-stream-registration
// race using a fresh database check after the stream joins the revocation
// registry. Keep the same header/legacy credential transport policy as initial
// authentication. review-2026-10-23 R02
func RevalidateClientIdentity(c *gin.Context) bool {
	token, _ := extractClientToken(c)
	valid, err := clients.ClientTokenMatches(ClientUUIDFromContext(c), token)
	return err == nil && valid
}

func extractBearerAPIKey(header string) (string, bool) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	value := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	if value == "" {
		return "", false
	}
	return value, true
}

// validateAPIKeyFunc 是 config.ValidateAPIKey 的测试 seam（与 websocketConnector 同模式）。
// 生产代码使用真实实现，测试可替换为返回 (true,false,err) 来验证 fail-closed 行为。
var validateAPIKeyFunc = config.ValidateAPIKey

func validateAPIKeyHeader(header string) (string, bool) {
	candidate, ok := extractBearerAPIKey(header)
	if !ok {
		return "", false
	}
	valid, migrated, err := validateAPIKeyFunc(candidate)
	if err != nil {
		// fail-closed（review）：ValidateAPIKey 在迁移写库失败时返回 (valid=true, err)，
		// 若按 valid 放行则构成 fail-open（认证通过 + 错误被静默降级）。
		// 这里改为拒绝请求：迁移是幂等的，下次请求成功写库后仍能正常迁移。
		logutil.Error("AUTH", "api key validation storage error; rejecting request",
			slog.String("error", err.Error()),
		)
		return "", false
	}
	if migrated {
		logutil.Info("AUTH", "migrated legacy plaintext api key to hashed storage")
	}
	if !valid {
		return "", false
	}
	return candidate, true
}

// DeriveAPIKeyAuditUUID 基于已验证的 API Key 派生稳定的审计 UUID（review-2026-07-21 N4）。
// 用 SHA-256 的前 16 字节按 UUID 格式组装，使审计日志可区分不同 API Key 的请求，
// 且不暴露原始 key。同一 key 的所有请求获得相同 UUID（可追溯）。
func DeriveAPIKeyAuditUUID(rawAPIKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawAPIKey)))
	// 取前 16 字节，按 8-4-4-4-12 格式组装 UUID v4 风格字符串
	b := sum[:16]
	// 设置 version 和 variant 位使其看起来像 UUID v4（仅美观，不用于密码学）
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
