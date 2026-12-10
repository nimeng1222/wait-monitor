package log

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

var sqlLikeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// escapeSQLLike escapes SQL LIKE wildcard characters so user search input
// matches literally with ESCAPE '\'. review-2026-12-10
func escapeSQLLike(s string) string {
	return sqlLikeEscaper.Replace(s)
}

func applyLogFilters(db *gorm.DB, msgType, uuid, keyword string) *gorm.DB {
	query := db.Model(&models.Log{})

	msgType = strings.TrimSpace(msgType)
	if msgType != "" {
		query = query.Where("LOWER(msg_type) = ?", strings.ToLower(msgType))
	}

	uuid = strings.TrimSpace(uuid)
	if uuid != "" {
		query = query.Where("LOWER(uuid) LIKE ? ESCAPE '\\'", "%"+escapeSQLLike(strings.ToLower(uuid))+"%")
	}

	keyword = strings.TrimSpace(keyword)
	if keyword != "" {
		likeKeyword := "%" + escapeSQLLike(strings.ToLower(keyword)) + "%"
		query = query.Where(
			"LOWER(message) LIKE ? ESCAPE '\\' OR LOWER(ip) LIKE ? ESCAPE '\\' OR LOWER(msg_type) LIKE ? ESCAPE '\\'",
			likeKeyword,
			likeKeyword,
			likeKeyword,
		)
	}

	return query
}

const (
	// maxLogPageSize 是单页审计日志的最大条数。
	maxLogPageSize = 500
	// maxLogPage 防止 (page-1)*limit 整数溢出及深度扫描 DoS（review-2026-12-10）。
	maxLogPage = 100000
)

func GetLogs(c *gin.Context) {
	limit := c.Query("limit")
	if limit == "" {
		limit = "100" // Default to 100 logs if not specified
	}
	page := c.Query("page")
	if page == "" {
		page = "1" // Default to page 1 if not specified
	}
	// Convert limit and page to integers
	// If conversion fails, return an error without echoing raw query input.
	limitInt, err := strconv.Atoi(limit)
	if err != nil || limitInt <= 0 {
		api.RespondError(c, 400, "Invalid limit parameter")
		return
	}
	// limit 原本没有上限：?limit=99999999 会把整张审计表一次读进内存再序列化成
	// JSON，单个请求就能把进程顶到 OOM。分页接口必须有硬上限。review-2026-07-26 P2
	if limitInt > maxLogPageSize {
		limitInt = maxLogPageSize
	}
	pageInt, err := strconv.Atoi(page)
	if err != nil || pageInt <= 0 || pageInt > maxLogPage {
		api.RespondError(c, 400, "Invalid page parameter")
		return
	}
	db := dbcore.GetDBInstance()
	var logs []models.Log
	// 添加分页：计算偏移量并限制数量
	offset := (pageInt - 1) * limitInt
	msgType := c.Query("msg_type")
	uuid := c.Query("uuid")
	keyword := c.Query("keyword")
	baseQuery := applyLogFilters(db, msgType, uuid, keyword)

	var total int64
	if err := baseQuery.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		api.RespondErrorInternal(c, 500, "Failed to count logs", err)
		return
	}

	if err := baseQuery.Session(&gorm.Session{}).Order("time desc").Limit(limitInt).Offset(offset).Find(&logs).Error; err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve logs", err)
		return
	}
	api.RespondSuccess(c, gin.H{"logs": logs, "total": total})
}
