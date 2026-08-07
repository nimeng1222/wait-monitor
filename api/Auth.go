package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	logutil "github.com/wait/wait/utils/log"
	"gorm.io/gorm"
)

const (
	RoleAdmin  = "admin"
	RoleClient = "client"
	RoleGuest  = "guest"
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

func legacyClientTokenTransportAllowedForPath(path string) bool {
	switch path {
	case "/api/clients/report", "/api/clients/uploadBasicInfo":
		return true
	default:
		return false
	}
}

// IdentityMiddleware 统一身份识别中间件，在路由栈最外层运行。
// 负责识别当前请求者身份（Admin / Client / Guest），并写入 Context。
func IdentityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1. API Key 认证
		apiKeyHeader := c.GetHeader("Authorization")
		if apiKeyValue, ok := validateAPIKeyHeader(apiKeyHeader); ok {
			// 基于已验证 API Key 的 SHA-256 派生稳定审计 UUID（review-2026-07-21 N4）。
			// 这样审计日志能区分 API Key 请求与用户会话请求；未来多 key 场景也能区分不同 key。
			// 不暴露原始 key，仅用哈希前 16 字节格式化为 UUID。
			apiKeyUUID := DeriveAPIKeyAuditUUID(apiKeyValue)
			c.Set("role", RoleAdmin)
			c.Set("api_key", apiKeyValue)
			c.Set("uuid", apiKeyUUID)
			auditlog.Log(c.ClientIP(), apiKeyUUID, fmt.Sprintf("authenticated via api key: %s %s", c.Request.Method, c.Request.URL.Path), "auth")
			c.Next()
			return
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

// --- 私有站点访问控制 ---

var publicPaths = []string{
	"/ping",
	"/api/public",
	"/api/login",
	"/api/me",
	"/api/oauth",
	"/api/oauth_callback",
	"/api/version",
	// "/api/recent" 曾经在这里，但它返回的是节点完整的实时上报缓冲区
	// （CPU/内存/交换/磁盘/负载/网络计数器/进程与连接数）。前缀白名单会在
	// privateSite 判断之前就放行，于是私有站点模式对它完全无效：任何知道
	// 节点 UUID 的人不带 cookie 也能读到全部遥测。它的同类接口
	// （/api/nodes、/api/records/*、/api/rpc2）都没有被白名单，行为本就不一致。
	// review-2026-07-26 P1-4
	"/api/admin",    // 由 RequireRole 处理
	"/api/clients/", // 由 RequireRole 处理
}

// PrivateSiteMiddleware 私有站点访问控制。
// 依赖 IdentityMiddleware 已设置的 role，对未认证的访客在私有站点模式下进行拦截。
func PrivateSiteMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 已认证用户直接放行
		if GetRole(c) != RoleGuest {
			c.Next()
			return
		}

		path := c.Request.URL.Path

		// 公开路径直接放行
		for _, p := range publicPaths {
			if strings.HasPrefix(path, p) {
				c.Next()
				return
			}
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
		if hasTempAccess(c) {
			c.Next()
			return
		}

		RespondError(c, http.StatusUnauthorized, "Private site is enabled, please login first.")
		c.Abort()
	}
}

func hasTempAccess(c *gin.Context) bool {
	tempKey, err := c.Cookie("temp_key")
	if err != nil {
		return false
	}
	expireAt, err := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	if err != nil {
		return false
	}
	allowKey, err := config.GetAs[string]("tempory_share_token", "")
	if err != nil {
		return false
	}
	if allowKey == "" || subtle.ConstantTimeCompare([]byte(tempKey), []byte(allowKey)) != 1 {
		return false
	}
	return expireAt >= time.Now().Unix()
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

func isApiKeyValid(apiKey string) bool {
	_, ok := validateAPIKeyHeader(apiKey)
	return ok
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
