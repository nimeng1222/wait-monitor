package api

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/common"

	"strconv"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils"
	logutil "github.com/wait/wait/utils/log"
)

var (
	Records = cache.New(1*time.Minute, 1*time.Minute)
)

// RecordsRMWMu 串行化对 Records 的 read-modify-write（review-P0 #3 / review 返工 #4）。
// go-cache 的 Get/Set/Delete 各自线程安全，但「读出切片→改→写回」这个复合操作没有锁
// 保护，并发 RMW 会互相覆盖丢数据。所有对 Records 的 RMW 都必须持有此锁：
//   - api/client.SaveClientReport：Get → trim → append → Set
//   - 本文件 SaveClientReportToDB：Items → per-uuid filter → Set/Delete
//
// 锁约定：锁内只做缓存操作与内存计算，禁止在锁内写 DB 或获取其他锁；
// 两边都只有「单层 RecordsRMWMu」这一把锁，不存在嵌套，故无 ABBA 死锁风险。
// 粒度是全局而非 per-uuid：hotspot 是「同一 uuid 的 HTTP+WS 并发上报」，
// 全局锁的竞争窗口很短（只保护 Get/Items+trim/filter+Set/Delete），开销可接受。
var RecordsRMWMu sync.Mutex

const defaultRequestBodyLimitBytes int64 = 1 << 20

// reportDrainWriteBatchSize is the batch size for bulk inserts during report drain.
const reportDrainWriteBatchSize = 256

func ApplyRequestBodyLimit(c *gin.Context, maxBytes int64) {
	if c == nil || c.Request == nil || c.Request.Body == nil || c.Writer == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = defaultRequestBodyLimitBytes
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
}

func LimitRequestBody(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if maxBytes <= 0 {
			maxBytes = defaultRequestBodyLimitBytes
		}
		if c.Request.ContentLength > maxBytes {
			RespondError(c, http.StatusRequestEntityTooLarge, "Request body too large")
			c.Abort()
			return
		}
		ApplyRequestBodyLimit(c, maxBytes)
		c.Next()
	}
}

func ContextString(c *gin.Context, key string) string {
	if c == nil {
		return ""
	}
	raw, exists := c.Get(key)
	if !exists {
		return ""
	}
	value, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func RequesterUUIDFromContext(c *gin.Context) string {
	return ContextString(c, "uuid")
}

func ClientUUIDFromContext(c *gin.Context) string {
	return ContextString(c, "client_uuid")
}

// IsAPIKeyRequest 表示本次请求是用面板 API Key 认证的，而不是用户会话。
//
// 用于区分「一个人拿着自己的会话在操作」和「一个自动化凭证在操作」：API Key 没有
// 密码可以二次出示，所以改密码这类需要重新证明身份的操作必须走会话。
// review-2026-07-26 P1-2
func IsAPIKeyRequest(c *gin.Context) bool {
	return ContextString(c, "api_key") != ""
}

func SaveClientReportToDB() error {
	// Single timestamp for the entire drain cycle: consistent timestamps across
	// AverageReport/AverageGPUReports, and avoids repeated time.Now() calls.
	now := time.Now()
	lastMinuteUnix := now.Add(-time.Minute).Unix()

	// drain 的「Items 快照 → per-uuid filter → Set/Delete」整体也是 RMW，必须与
	// SaveClientReport 共用同一把 RecordsRMWMu（review 返工 #4）：否则 report 在
	// 快照与 Set 之间到达时会被过期快照覆盖丢失。锁内只做缓存操作和内存过滤；
	// 聚合与 DB 批量插入放在锁外，避免阻塞上报路径。
	RecordsRMWMu.Lock()
	items := Records.Items()
	type drainedReports struct {
		uuid     string
		filtered []common.Report
	}
	drained := make([]drainedReports, 0, len(items))

	// 遍历所有客户端记录
	for uuid, x := range items {
		if uuid == "" {
			continue
		}

		reports, ok := x.Object.([]common.Report)
		if !ok {
			logutil.Warn("REPORT", "invalid report cache payload type",
				slog.String("client_uuid", uuid),
			)
			continue
		}

		// 过滤一分钟前的记录
		filtered := make([]common.Report, 0, len(reports))
		for _, r := range reports {
			if r.UpdatedAt.Unix() >= lastMinuteUnix {
				filtered = append(filtered, r)
			}
		}

		if len(filtered) == 0 {
			// 无最近数据：删除缓存 entry，避免离线客户端长期参与全量遍历
			Records.Delete(uuid)
			continue
		}
		Records.Set(uuid, filtered, cache.DefaultExpiration)
		drained = append(drained, drainedReports{uuid: uuid, filtered: filtered})
	}
	RecordsRMWMu.Unlock()

	records := make([]models.Record, 0, len(drained))
	gpuRecords := make([]models.GPURecord, 0, len(drained))
	for _, d := range drained {
		// 计算平均报告并添加到记录列表（使用统一的 now）
		r := utils.AverageReport(d.uuid, now, d.filtered, 0.3)
		records = append(records, r)

		// 使用与其他数据相同的聚合逻辑处理GPU数据
		gpuAggregated := utils.AverageGPUReports(d.uuid, now, d.filtered, 0.3)
		gpuRecords = append(gpuRecords, gpuAggregated...)
	}

	// 批量插入数据库前去重（client与time共同构成唯一键）
	db := dbcore.GetDBInstance()

	if len(records) > 0 {
		unique := make(map[string]models.Record, len(records))
		for _, rec := range records {
			key := rec.Client + "_" + strconv.FormatInt(rec.Time.ToTime().Unix(), 10)
			unique[key] = rec
		}
		deduped := make([]models.Record, 0, len(unique))
		for _, rec := range unique {
			deduped = append(deduped, rec)
		}
		if err := db.Model(&models.Record{}).CreateInBatches(&deduped, reportDrainWriteBatchSize).Error; err != nil {
			logutil.Error("REPORT", "failed to save aggregated records",
				slog.Int("count", len(deduped)),
				slog.String("error", err.Error()),
			)
			return err
		}
	}

	// 批量插入GPU记录
	if len(gpuRecords) > 0 {
		// GPU记录也需要去重，防止重复插入
		gpuUnique := make(map[string]models.GPURecord, len(gpuRecords))
		for _, rec := range gpuRecords {
			key := rec.Client + "_" + strconv.Itoa(rec.DeviceIndex) + "_" + strconv.FormatInt(rec.Time.ToTime().Unix(), 10)
			gpuUnique[key] = rec
		}
		gpuDeduped := make([]models.GPURecord, 0, len(gpuUnique))
		for _, rec := range gpuUnique {
			gpuDeduped = append(gpuDeduped, rec)
		}
		if err := db.Model(&models.GPURecord{}).CreateInBatches(&gpuDeduped, reportDrainWriteBatchSize).Error; err != nil {
			logutil.Error("REPORT", "failed to save aggregated gpu records",
				slog.Int("count", len(gpuDeduped)),
				slog.String("error", err.Error()),
			)
			return err
		}
	}

	return nil
}

type Response struct {
	Status  string      `json:"status"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// Respond sends a standardized JSON response.
func Respond(c *gin.Context, httpStatus int, status string, message string, data interface{}) {
	c.JSON(httpStatus, Response{Status: status, Message: message, Data: data})
}

// RespondSuccess sends a success response with data.
func RespondSuccess(c *gin.Context, data interface{}) {
	Respond(c, http.StatusOK, "success", "", data)
}

// RespondSuccessMessage sends a success response with message and data.
func RespondSuccessMessage(c *gin.Context, message string, data interface{}) {
	Respond(c, http.StatusOK, "success", message, data)
}

// RespondError sends an error response with message.
func RespondError(c *gin.Context, httpStatus int, message string) {
	Respond(c, httpStatus, "error", message, nil)
}

// RespondErrorInternal 发送对外脱敏的错误响应，同时把内部 err 详情写入日志。
// 用于替换散落各处的 RespondError(c, code, "..."+err.Error()) 写法（review Low）：
// 原写法把底层错误（DB 路径、文件路径、栈信息）直接拼到响应体返给客户端，可能泄露内部细节。
// 改用本 helper 后：客户端只看到 publicMsg，err 详情经 slog 落到日志便于排查。
// publicMsg 应是面向用户的通用提示，不含敏感信息；err 为 nil 时退化为普通 RespondError。
func RespondErrorInternal(c *gin.Context, httpStatus int, publicMsg string, err error) {
	if err != nil {
		logutil.Error("API", publicMsg,
			slog.Int("status", httpStatus),
			slog.String("method", c.Request.Method),
			slog.String("path", c.Request.URL.Path),
			slog.String("error", err.Error()),
		)
	}
	Respond(c, httpStatus, "error", publicMsg, nil)
}
