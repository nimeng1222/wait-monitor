package admin

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	clientapi "github.com/wait/wait/api/client"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/ws"
	"gorm.io/gorm"
)

var (
	adminDeleteClient        = clients.DeleteClient
	adminGetClientByUUID     = clients.GetClientByUUID
	adminListClientBasicInfo = func(limit, offset int, keyword string) ([]models.Client, int64, int64, error) {
		return clients.ListClientBasicInfo(clients.ClientListOptions{
			Limit:   limit,
			Offset:  offset,
			Keyword: keyword,
		})
	}
	adminResetClientTokenByUUID = clients.ResetClientToken
)

const (
	defaultClientListLimit = 200
	maxClientListLimit     = 200
	maxClientListPage      = 100000 // review-2026-12-10: cap page to prevent offset overflow
	maxAdminClientNameLen  = 128
)

func validateAdminClientName(name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	if utf8.RuneCountInString(trimmed) > maxAdminClientNameLen || hasControlRune(trimmed) {
		return "", false
	}
	return trimmed, true
}

func isClientValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, prefix := range []string{
		"invalid client UUID",
		"no fields to update",
		"billing_cycle must be",
		"purchase_date must be",
		"expired_at must be",
		"traffic_reset_type must be",
		"traffic_limit must be",
	} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

var editableClientFields = map[string]struct{}{
	"name":               {},
	"remark":             {},
	"public_remark":      {},
	"weight":             {},
	"price":              {},
	"billing_cycle":      {},
	"auto_renewal":       {},
	"currency":           {},
	"purchase_date":      {},
	"expired_at":         {},
	"group":              {},
	"tags":               {},
	"hidden":             {},
	"traffic_limit":      {},
	"traffic_limit_type": {},
	"traffic_reset_type": {},
}

func buildAdminClientResponse(client models.Client) gin.H {
	return gin.H{
		"uuid":               client.UUID,
		"name":               client.Name,
		"cpu_name":           client.CpuName,
		"virtualization":     client.Virtualization,
		"arch":               client.Arch,
		"cpu_cores":          client.CpuCores,
		"os":                 client.OS,
		"kernel_version":     client.KernelVersion,
		"gpu_name":           client.GpuName,
		"ipv4":               client.IPv4,
		"ipv6":               client.IPv6,
		"region":             client.Region,
		"remark":             client.Remark,
		"public_remark":      client.PublicRemark,
		"mem_total":          client.MemTotal,
		"swap_total":         client.SwapTotal,
		"disk_total":         client.DiskTotal,
		"version":            client.Version,
		"weight":             client.Weight,
		"price":              client.Price,
		"billing_cycle":      client.BillingCycle,
		"auto_renewal":       client.AutoRenewal,
		"currency":           client.Currency,
		"purchase_date":      client.PurchaseDate,
		"expired_at":         client.ExpiredAt,
		"group":              client.Group,
		"tags":               client.Tags,
		"hidden":             client.Hidden,
		"traffic_limit":      client.TrafficLimit,
		"traffic_limit_type": client.TrafficLimitType,
		"traffic_reset_type": client.TrafficResetType,
		"created_at":         client.CreatedAt,
		"updated_at":         client.UpdatedAt,
	}
}

func AddClient(c *gin.Context) {
	// review-2026-11-30: validate requester identity before mutating the database.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	// review-2026-12-10: allow empty request body (auto-named client), but reject
	// malformed JSON with 400 and validate name length/control characters.
	if err := c.ShouldBindJSON(&req); err != nil {
		if !errors.Is(err, io.EOF) {
			api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
			return
		}
	}
	cleanName, ok := validateAdminClientName(req.Name)
	if !ok {
		api.RespondError(c, http.StatusBadRequest, "Client name must be at most 128 characters with no control characters")
		return
	}
	if cleanName == "" {
		uuid, token, err := clients.CreateClient()
		if err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
			return
		}
		auditlog.Log(c.ClientIP(), requesterUUID, "create client:"+uuid, "info")
		c.JSON(http.StatusOK, gin.H{"status": "success", "uuid": uuid, "token": token})
		return
	}
	uuid, token, err := clients.CreateClientWithName(cleanName)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "create client:"+uuid, "info")
	c.JSON(http.StatusOK, gin.H{"status": "success", "uuid": uuid, "token": token, "message": ""})
}

func filterEditableClientUpdates(req map[string]interface{}) (map[string]interface{}, []string) {
	updates := make(map[string]interface{}, len(req))
	rejected := make([]string, 0)
	for key, value := range req {
		if _, ok := editableClientFields[key]; !ok {
			rejected = append(rejected, key)
			continue
		}
		updates[key] = value
	}
	return updates, rejected
}

func EditClient(c *gin.Context) {
	// review-2026-11-30: validate requester identity before mutating the database.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req = make(map[string]interface{})
	uuid := c.Param("uuid")
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	if uuid == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid or missing UUID")
		return
	}
	updates, rejected := filterEditableClientUpdates(req)
	if len(rejected) > 0 {
		api.RespondError(c, http.StatusBadRequest, "Unsupported client fields: "+strings.Join(rejected, ", "))
		return
	}
	if len(updates) == 0 {
		api.RespondError(c, http.StatusBadRequest, "No editable client fields provided")
		return
	}
	if nameVal, hasName := updates["name"]; hasName {
		nameStr, isStr := nameVal.(string)
		if !isStr {
			api.RespondError(c, http.StatusBadRequest, "Client name must be a string")
			return
		}
		cleanName, ok := validateAdminClientName(nameStr)
		if !ok {
			api.RespondError(c, http.StatusBadRequest, "Client name must be at most 128 characters with no control characters")
			return
		}
		updates["name"] = cleanName
	}
	updates["uuid"] = uuid
	err := clients.SaveClient(updates)
	if err != nil {
		// review-2026-12-10: return 400 on validation errors and 404 on missing client instead of 500.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			api.RespondError(c, http.StatusNotFound, "Client not found")
			return
		}
		if isClientValidationError(err) {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "edit client:"+uuid, "info")
	c.JSON(http.StatusOK, gin.H{"status": "success"})
}

func deleteCachedClientReports(uuid string) {
	api.RecordsRMWMu.Lock()
	if existing, found := api.Records.Get(uuid); found {
		if cached, ok := existing.([]common.Report); ok {
			api.RecordsSampleCount -= len(cached)
			if api.RecordsSampleCount < 0 {
				api.RecordsSampleCount = 0
			}
		}
		api.Records.Delete(uuid)
	}
	api.RecordsRMWMu.Unlock()
}

func RemoveClient(c *gin.Context) {
	uuid := c.Param("uuid")
	// 先校验请求者身份，避免在未授权时就已经删除数据。
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	err := adminDeleteClient(uuid)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete client", err)
		return
	}
	// review-2026-11-30 P2-6: revoke connection and scrub all in-memory client
	// state (api.Records, POST presence timer, offline/traffic notifier state)
	// so deleted clients leave no timers, cached samples, or phantom alerts.
	connectionregistry.RevokeAgent(uuid)
	ws.DeleteConnectedClients(uuid)
	ws.ClearPresence(uuid) // 清理非 WS agent（HTTP POST）的在线状态残留
	ws.DeleteLatestReport(uuid)
	clientapi.ClearPostPresence(uuid)
	notifier.ClearClientState(uuid)
	deleteCachedClientReports(uuid)
	auditlog.Log(c.ClientIP(), requesterUUID, "delete client:"+uuid, "warn")
	c.JSON(200, gin.H{"status": "success"})
}

func ClearRecord(c *gin.Context) {
	// review-2026-11-30: validate requester identity before mutating the database.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if err := records.DeleteAll(); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete Record", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "clear records", "warn")
	c.JSON(200, gin.H{"status": "success"})
}

func GetClient(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid or missing UUID")
		return
	}

	result, err := adminGetClientByUUID(uuid)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	c.JSON(http.StatusOK, buildAdminClientResponse(result))
}

func ListClients(c *gin.Context) {
	limit := parseClientListLimit(c.Query("limit"))
	page := parseClientListPage(c.Query("page"))
	keyword := strings.TrimSpace(c.Query("keyword"))
	offset := (page - 1) * limit

	cls, filteredCount, totalCount, err := adminListClientBasicInfo(limit, offset, keyword)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	c.Header("X-Page", strconv.Itoa(page))
	c.Header("X-Limit", strconv.Itoa(limit))
	c.Header("X-Total-Count", strconv.FormatInt(filteredCount, 10))
	c.Header("X-Total-Unfiltered-Count", strconv.FormatInt(totalCount, 10))

	response := make([]gin.H, 0, len(cls))
	for _, client := range cls {
		response = append(response, buildAdminClientResponse(client))
	}
	c.JSON(http.StatusOK, response)
}

func parseClientListLimit(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultClientListLimit
	}

	limit, err := strconv.Atoi(value)
	if err != nil || limit <= 0 {
		return defaultClientListLimit
	}
	if limit > maxClientListLimit {
		return maxClientListLimit
	}
	return limit
}

func parseClientListPage(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 1
	}

	page, err := strconv.Atoi(value)
	if err != nil || page <= 0 {
		return 1
	}
	if page > maxClientListPage {
		return maxClientListPage
	}
	return page
}

// ResetClientToken 轮换指定 client 的 agent token 并一次性返回明文。
//
// 库里只存 token 的 sha256，面板拿不回原值，所以「查看 token」在实现上必然是
// 「重置并返回新值」。原来这个接口叫 GetClientToken 且注册在 GET 上，名字和
// HTTP 语义都在说谎：GET 被 RequireCSRF 豁免，且任何幂等重放（浏览器预取、
// 巡检爬虫、带 API Key 的清单同步）都会静默轮换凭证，让线上 agent 掉线到重装为止。
// review-2026-07-26 P1-1
func ResetClientToken(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid or missing UUID")
		return
	}

	// 先校验请求者身份，避免在未授权时就已经重置 token。
	requesterUUIDStr := api.RequesterUUIDFromContext(c)
	if requesterUUIDStr == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	token, err := adminResetClientTokenByUUID(uuid)
	if errors.Is(err, clients.ErrClientNotFound) {
		api.RespondError(c, http.StatusNotFound, "Client not found")
		return
	}
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	connectionregistry.RevokeAgent(uuid)
	ws.DeleteConnectedClients(uuid)
	ws.ClearPresence(uuid)
	auditlog.Log(c.ClientIP(), requesterUUIDStr, "reset client token:"+uuid, "warn")
	c.JSON(http.StatusOK, gin.H{"status": "success", "token": token, "message": ""})
}
