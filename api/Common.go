package api

import (
	"log/slog"
	"net/http"
	"strings"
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

const defaultRequestBodyLimitBytes int64 = 1 << 20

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

func SaveClientReportToDB() error {
	lastMinute := time.Now().Add(-time.Minute).Unix()
	var records []models.Record
	var gpuRecords []models.GPURecord

	// 遍历所有客户端记录
	for uuid, x := range Records.Items() {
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
		var filtered []common.Report
		for _, r := range reports {
			if r.UpdatedAt.Unix() >= lastMinute {
				filtered = append(filtered, r)
			}
		}

		// 更新缓存
		Records.Set(uuid, filtered, cache.DefaultExpiration)

		// 计算平均报告并添加到记录列表
		if len(filtered) > 0 {
			r := utils.AverageReport(uuid, time.Now(), filtered, 0.3)
			records = append(records, r)

			// 使用与其他数据相同的聚合逻辑处理GPU数据
			gpuAggregated := utils.AverageGPUReports(uuid, time.Now(), filtered, 0.3)
			gpuRecords = append(gpuRecords, gpuAggregated...)
		}
	}

	// 批量插入数据库前去重（client与time共同构成唯一键）
	db := dbcore.GetDBInstance()

	if len(records) > 0 {
		unique := make(map[string]models.Record)
		for _, rec := range records {
			key := rec.Client + "_" + strconv.FormatInt(rec.Time.ToTime().Unix(), 10)
			unique[key] = rec
		}
		var deduped []models.Record
		for _, rec := range unique {
			deduped = append(deduped, rec)
		}
		if err := db.Model(&models.Record{}).Create(&deduped).Error; err != nil {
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
		gpuUnique := make(map[string]models.GPURecord)
		for _, rec := range gpuRecords {
			key := rec.Client + "_" + strconv.Itoa(rec.DeviceIndex) + "_" + strconv.FormatInt(rec.Time.ToTime().Unix(), 10)
			gpuUnique[key] = rec
		}
		var gpuDeduped []models.GPURecord
		for _, rec := range gpuUnique {
			gpuDeduped = append(gpuDeduped, rec)
		}
		if err := db.Model(&models.GPURecord{}).Create(&gpuDeduped).Error; err != nil {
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
