package admin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/ws"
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
)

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
	var req struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Name == "" {
		uuid, token, err := clients.CreateClient()
		if err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "success", "uuid": uuid, "token": token})
		return
	}
	uuid, token, err := clients.CreateClientWithName(req.Name)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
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
	updates["uuid"] = uuid
	err := clients.SaveClient(updates)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "edit client:"+uuid, "info")
	c.JSON(http.StatusOK, gin.H{"status": "success"})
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
	auditlog.Log(c.ClientIP(), requesterUUID, "delete client:"+uuid, "warn")
	c.JSON(200, gin.H{"status": "success"})
	connectionregistry.RevokeAgent(uuid)
	ws.DeleteConnectedClients(uuid)
	ws.ClearPresence(uuid) // 清理非 WS agent（gRPC/HTTP POST）的在线状态残留
	ws.DeleteLatestReport(uuid)
}

// ForceRemoveClient schedules a remote uninstall command through the hardened exec path.
func ForceRemoveClient(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid or missing UUID")
		return
	}

	allowed, err := execAllowed()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to read remote execution setting", err)
		return
	}
	if !allowed {
		api.RespondError(c, 403, "Remote execution is disabled")
		return
	}

	var req struct {
		Reason        string `json:"reason"`
		ConfirmPhrase string `json:"confirm_phrase"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid or missing request body", err)
		return
	}

	normalizedReason, err := normalizeExecReason(req.Reason)
	if err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	normalizedConfirmPhrase, err := normalizeExecConfirmPhrase(req.ConfirmPhrase)
	if err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	if err := validateExecApprovalForRisk(execRiskLevelHigh, normalizedReason, true, normalizedConfirmPhrase, 1); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}

	clientInfo, err := adminGetClientByUUID(uuid)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to load client", err)
		return
	}

	requesterUUIDStr := api.RequesterUUIDFromContext(c)
	if requesterUUIDStr == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	dispatchResult, err := dispatchExecTask(execDispatchRequest{
		Command:       execActionUninstallAgent,
		Payload:       execTaskPayload{Action: execActionUninstallAgent, Args: []string{clientInfo.OS}},
		Clients:       []string{uuid},
		Reason:        normalizedReason,
		RiskLevel:     execRiskLevelHigh,
		RequesterUUID: requesterUUIDStr,
		RequestIP:     c.ClientIP(),
	})
	if err != nil {
		if errors.Is(err, errNoConnectedExecClients) {
			api.RespondError(c, 400, "Client is offline; use remove to delete the record only")
			return
		}
		api.RespondErrorInternal(c, 500, "Failed to create uninstall task", err)
		return
	}

	auditlog.Log(c.ClientIP(), requesterUUIDStr, "schedule remote uninstall:"+uuid+" task:"+dispatchResult.TaskID, "warn")
	api.RespondSuccess(c, gin.H{
		"uuid":            uuid,
		"task_id":         dispatchResult.TaskID,
		"clients":         dispatchResult.DispatchedClients,
		"risk_level":      dispatchResult.RiskLevel,
		"failed_clients":  dispatchResult.FailedClients,
		"offline_clients": dispatchResult.OfflineClients,
	})
}

func usesWindowsShell(targetOS string) bool {
	return strings.Contains(strings.ToLower(targetOS), "windows")
}

func ClearRecord(c *gin.Context) {
	if err := records.DeleteAll(); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete Record", err)
		return
	}
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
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
