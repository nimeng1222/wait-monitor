package log

import (
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// sensitiveQueryKeys 是绝不能落进明文日志的 query 参数。
//
// 访问日志原样打印 RawQuery，于是临时分享 token、OAuth 授权码、legacy 的
// client token 全都进了日志文件 —— 而日志的读取权限通常比这些凭证本身宽得多
// （运维、日志采集、备份）。这些值一旦落盘，等于凭证泄露面被放大了一圈。
// review-2026-07-26 P2
var sensitiveQueryKeys = map[string]struct{}{
	"temp_key":     {},
	"token":        {},
	"code":         {},
	"state":        {},
	"api_key":      {},
	"access_token": {},
	"password":     {},
	"secret":       {},
	// legacy 的 client token 走的就是这个 query 参数
	// （api/jsonRpc/JsonRpc.go:322，由 WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN 启用），
	// 也正是本函数注释里点名要挡住的那一个。review-2026-07-26 复审
	"authorization": {},
}

// redactQuery 保留 query 的结构（便于排障），但把敏感参数的值替换成 REDACTED。
// 解析失败时整体打码，绝不回退成"原样输出"。
func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "[unparsable-query-redacted]"
	}
	for key := range values {
		// 大小写不敏感：query 参数名没有规范化，Authorization / authorization 都会出现。
		if _, sensitive := sensitiveQueryKeys[strings.ToLower(key)]; !sensitive {
			continue
		}
		for i := range values[key] {
			values[key][i] = "REDACTED"
		}
	}
	return values.Encode()
}

// GinLogger 返回一个 gin.HandlerFunc，用于记录 HTTP 请求
func GinLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path
		query := redactQuery(c.Request.URL.RawQuery)

		// 处理请求
		c.Next()

		// 计算延迟
		latency := time.Since(start)

		// 获取状态码
		statusCode := c.Writer.Status()

		statusCodeColored := func(code int) string {
			if code >= 500 {
				return Red("%d", code)
			} else if code >= 400 {
				return Yellow("%d", code)
			} else if code >= 300 {
				return Cyan("%d", code)
			} else {
				return Green("%d", code)
			}
		}(statusCode)

		msg := fmt.Sprintf("%s %s %s", statusCodeColored, c.Request.Method, path)
		if query != "" {
			msg += "?" + query
		}
		msg += fmt.Sprintf(" | %s | %s", c.ClientIP(), latency)

		if len(c.Errors) > 0 {
			msg += " | " + c.Errors.String()
		}

		handler := slog.Default().Handler()
		var level slog.Level
		if statusCode >= 500 {
			level = slog.LevelError
		} else {
			level = slog.LevelInfo
		}

		r := slog.NewRecord(time.Now(), level, msg, 0)
		r.AddAttrs(slog.String("_group", "GIN")) // 添加分组标识
		handler.Handle(c.Request.Context(), r)
	}
}

// GinRecovery 返回一个 gin.HandlerFunc，用于恢复 panic
func GinRecovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				msg := fmt.Sprintf("panic recovered: %v | %s %s", err, c.Request.Method, c.Request.URL.Path)
				handler := slog.Default().Handler()
				r := slog.NewRecord(time.Now(), slog.LevelError, msg, 0)
				r.AddAttrs(slog.String("_group", "GIN"))
				handler.Handle(c.Request.Context(), r)
				c.AbortWithStatus(500)
			}
		}()
		c.Next()
	}
}
