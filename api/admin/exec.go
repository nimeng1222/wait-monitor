package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/ws"
)

const (
	maxExecCommandBytes        = 64 * 1024
	maxExecReasonBytes         = 512
	maxExecConfirmPhraseBytes  = 128
	execCommandPreviewLimit    = 96
	execAuditClientPreviewSize = 5
	execReasonPreviewLimit     = 96
	minExecReasonRunes         = 8
	execRiskLevelNormal        = "normal"
	execRiskLevelHigh          = "high"
	execHighRiskConfirmPhrase  = "EXECUTE HIGH RISK"
)

var (
	errNoConnectedExecClients     = errors.New("no clients connected")
	errNoSuccessfulExecDispatches = errors.New("failed to dispatch command to any connected clients")
)

type execMessageWriter interface {
	WriteMessage(messageType int, data []byte) error
}

type execDispatchRequest struct {
	Command       string
	Clients       []string
	Reason        string
	RiskLevel     string
	RequesterUUID string
	RequestIP     string
}

type execDispatchResult struct {
	TaskID            string
	DispatchedClients []string
	FailedClients     []string
	OfflineClients    []string
	RiskLevel         string
}

var (
	execCreateTask = tasks.CreateTask
	execSaveResult = tasks.SaveTaskResult
	execGenerateID = func() string {
		return utils.GenerateRandomString(16)
	}
	execAudit            = auditlog.Log
	execNow              = time.Now
	execAllowed          = func() (bool, error) { return config.GetAs[bool](config.AllowRemoteExecKey, false) }
	execConnectedClients = func() map[string]execMessageWriter {
		connected := ws.GetConnectedClients()
		writers := make(map[string]execMessageWriter, len(connected))
		for uuid, client := range connected {
			writers[uuid] = client
		}
		return writers
	}
)

var execHighRiskPatterns = []string{
	"rm -rf",
	"rm -fr",
	"rm -rf /",
	"rm -fr /",
	"mkfs",
	"fdisk ",
	"parted ",
	"wipefs",
	"dd if=",
	"shutdown",
	"reboot",
	"poweroff",
	"halt",
	"init 0",
	"init 6",
	"systemctl reboot",
	"systemctl poweroff",
	":(){",
}

func normalizeExecRequest(command string, clients []string) (string, []string, error) {
	normalizedCommand := strings.TrimSpace(command)
	if normalizedCommand == "" {
		return "", nil, fmt.Errorf("command is required")
	}
	if len([]byte(normalizedCommand)) > maxExecCommandBytes {
		return "", nil, fmt.Errorf("command exceeds %d bytes", maxExecCommandBytes)
	}

	seen := make(map[string]struct{}, len(clients))
	normalizedClients := make([]string, 0, len(clients))
	for _, client := range clients {
		client = strings.TrimSpace(client)
		if client == "" {
			continue
		}
		if _, exists := seen[client]; exists {
			continue
		}
		seen[client] = struct{}{}
		normalizedClients = append(normalizedClients, client)
	}
	if len(normalizedClients) == 0 {
		return "", nil, fmt.Errorf("at least one client is required")
	}

	return normalizedCommand, normalizedClients, nil
}

func normalizeExecReason(reason string) (string, error) {
	normalizedReason := strings.TrimSpace(reason)
	if len([]byte(normalizedReason)) > maxExecReasonBytes {
		return "", fmt.Errorf("reason exceeds %d bytes", maxExecReasonBytes)
	}
	return normalizedReason, nil
}

func normalizeExecConfirmPhrase(confirmPhrase string) (string, error) {
	normalizedConfirmPhrase := strings.ToUpper(strings.Join(strings.Fields(strings.TrimSpace(confirmPhrase)), " "))
	if len([]byte(normalizedConfirmPhrase)) > maxExecConfirmPhraseBytes {
		return "", fmt.Errorf("confirm phrase exceeds %d bytes", maxExecConfirmPhraseBytes)
	}
	return normalizedConfirmPhrase, nil
}

func normalizeExecCommandForMatching(command string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(command)), " "))
}

func classifyExecCommand(command string) string {
	normalizedCommand := normalizeExecCommandForMatching(command)
	if normalizedCommand == "" {
		return execRiskLevelNormal
	}
	if (strings.Contains(normalizedCommand, "curl ") || strings.Contains(normalizedCommand, "wget ")) &&
		(strings.Contains(normalizedCommand, "| sh") || strings.Contains(normalizedCommand, "| bash")) {
		return execRiskLevelHigh
	}
	for _, pattern := range execHighRiskPatterns {
		if strings.Contains(normalizedCommand, pattern) {
			return execRiskLevelHigh
		}
	}
	return execRiskLevelNormal
}

func buildExecConfirmPhrase(clientCount int) string {
	if clientCount > 1 {
		return fmt.Sprintf("%s ON %d NODES", execHighRiskConfirmPhrase, clientCount)
	}
	return execHighRiskConfirmPhrase
}

func validateExecApprovalForRisk(riskLevel, reason string, confirmHighRisk bool, confirmPhrase string, clientCount int) error {
	if riskLevel != execRiskLevelHigh {
		return nil
	}
	if utf8.RuneCountInString(reason) < minExecReasonRunes {
		return fmt.Errorf("high-risk command requires a reason with at least %d characters", minExecReasonRunes)
	}
	if !confirmHighRisk {
		return fmt.Errorf("high-risk command requires explicit confirmation")
	}
	requiredPhrase := buildExecConfirmPhrase(clientCount)
	if confirmPhrase != requiredPhrase {
		return fmt.Errorf("high-risk command requires confirmation phrase %q", requiredPhrase)
	}
	return nil
}

func validateExecApproval(command, reason string, confirmHighRisk bool, confirmPhrase string, clientCount int) (string, error) {
	riskLevel := classifyExecCommand(command)
	if err := validateExecApprovalForRisk(riskLevel, reason, confirmHighRisk, confirmPhrase, clientCount); err != nil {
		return "", err
	}
	return riskLevel, nil
}

func summarizeExecCommand(command string) string {
	preview := strings.Join(strings.Fields(command), " ")
	if preview == "" {
		return "<empty>"
	}
	if len(preview) <= execCommandPreviewLimit {
		return preview
	}
	return preview[:execCommandPreviewLimit-3] + "..."
}

func summarizeExecReason(reason string) string {
	preview := strings.Join(strings.Fields(reason), " ")
	if preview == "" {
		return "<none>"
	}
	if len(preview) <= execReasonPreviewLimit {
		return preview
	}
	return preview[:execReasonPreviewLimit-3] + "..."
}

func summarizeExecClients(clients []string) string {
	if len(clients) == 0 {
		return "[]"
	}
	if len(clients) <= execAuditClientPreviewSize {
		return "[" + strings.Join(clients, ",") + "]"
	}
	return fmt.Sprintf("[%s,+%d more]", strings.Join(clients[:execAuditClientPreviewSize], ","), len(clients)-execAuditClientPreviewSize)
}

func buildExecAuditMessage(taskID, command, reason, riskLevel string, requested, dispatched, failed, offline []string) string {
	return fmt.Sprintf(
		"exec task created: task_id=%s risk=%s requested=%d dispatched=%d failed=%d offline=%d clients=%s command=%q reason=%q",
		taskID,
		riskLevel,
		len(requested),
		len(dispatched),
		len(failed),
		len(offline),
		summarizeExecClients(requested),
		summarizeExecCommand(command),
		summarizeExecReason(reason),
	)
}

func saveExecFailure(taskID, clientUUID, result string) {
	_ = execSaveResult(taskID, clientUUID, result, -1, models.FromTime(execNow()))
}

func dispatchExecTask(req execDispatchRequest) (*execDispatchResult, error) {
	var onlineClients []string
	var offlineClients []string

	connectedClients := execConnectedClients()
	for _, uuid := range req.Clients {
		if client := connectedClients[uuid]; client != nil {
			onlineClients = append(onlineClients, uuid)
		} else {
			offlineClients = append(offlineClients, uuid)
		}
	}
	if len(onlineClients) == 0 {
		return nil, errNoConnectedExecClients
	}

	taskID := execGenerateID()
	requestedClients := append(append([]string{}, onlineClients...), offlineClients...)
	if err := execCreateTask(taskID, requestedClients, req.Command, tasks.CreateTaskOptions{
		Reason:      req.Reason,
		RiskLevel:   req.RiskLevel,
		RequestedBy: req.RequesterUUID,
		RequestIP:   req.RequestIP,
		CreatedAt:   models.FromTime(execNow()),
	}); err != nil {
		return nil, err
	}

	dispatchedClients := make([]string, 0, len(onlineClients))
	failedClients := make([]string, 0)
	for _, uuid := range onlineClients {
		var send struct {
			Message string `json:"message"`
			Command string `json:"command"`
			TaskId  string `json:"task_id"`
		}
		send.Message = "exec"
		send.Command = req.Command
		send.TaskId = taskID

		payload, _ := json.Marshal(send)
		client := connectedClients[uuid]
		if client != nil {
			if err := client.WriteMessage(websocket.TextMessage, payload); err != nil {
				failedClients = append(failedClients, uuid)
				saveExecFailure(taskID, uuid, "Dispatch failed: "+err.Error())
				continue
			}
		} else {
			failedClients = append(failedClients, uuid)
			saveExecFailure(taskID, uuid, "Dispatch failed: client connection is null")
			continue
		}
		dispatchedClients = append(dispatchedClients, uuid)
	}
	if len(offlineClients) > 0 {
		for _, uuid := range offlineClients {
			saveExecFailure(taskID, uuid, "Client offline!")
		}
	}

	execAudit(req.RequestIP, req.RequesterUUID, buildExecAuditMessage(taskID, req.Command, req.Reason, req.RiskLevel, requestedClients, dispatchedClients, failedClients, offlineClients), "warn")
	if len(dispatchedClients) == 0 {
		return nil, errNoSuccessfulExecDispatches
	}

	return &execDispatchResult{
		TaskID:            taskID,
		DispatchedClients: dispatchedClients,
		FailedClients:     failedClients,
		OfflineClients:    offlineClients,
		RiskLevel:         req.RiskLevel,
	}, nil
}

// 接受数据类型：
// - command: string
// - clients: []string (客户端 UUID 列表)
func Exec(c *gin.Context) {
	allowed, err := execAllowed()
	if err != nil {
		api.RespondError(c, 500, "Failed to read remote execution setting: "+err.Error())
		return
	}
	if !allowed {
		api.RespondError(c, 403, "Remote execution is disabled")
		return
	}

	var req struct {
		Command         string   `json:"command" binding:"required"`
		Clients         []string `json:"clients" binding:"required"`
		Reason          string   `json:"reason"`
		ConfirmHighRisk bool     `json:"confirm_high_risk"`
		ConfirmPhrase   string   `json:"confirm_phrase"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "Invalid or missing request body: "+err.Error())
		return
	}
	normalizedCommand, normalizedClients, err := normalizeExecRequest(req.Command, req.Clients)
	if err != nil {
		api.RespondError(c, 400, "Invalid request body: "+err.Error())
		return
	}
	req.Command = normalizedCommand
	req.Clients = normalizedClients
	normalizedReason, err := normalizeExecReason(req.Reason)
	if err != nil {
		api.RespondError(c, 400, "Invalid request body: "+err.Error())
		return
	}
	req.Reason = normalizedReason
	normalizedConfirmPhrase, err := normalizeExecConfirmPhrase(req.ConfirmPhrase)
	if err != nil {
		api.RespondError(c, 400, "Invalid request body: "+err.Error())
		return
	}
	req.ConfirmPhrase = normalizedConfirmPhrase
	riskLevel, err := validateExecApproval(req.Command, req.Reason, req.ConfirmHighRisk, req.ConfirmPhrase, len(req.Clients))
	if err != nil {
		api.RespondError(c, 400, "Invalid request body: "+err.Error())
		return
	}
	requesterUUIDStr := api.RequesterUUIDFromContext(c)
	if requesterUUIDStr == "" {
		execAudit(c.ClientIP(), "", "exec request rejected: missing requester identity", "warn")
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	dispatchResult, err := dispatchExecTask(execDispatchRequest{
		Command:       req.Command,
		Clients:       req.Clients,
		Reason:        req.Reason,
		RiskLevel:     riskLevel,
		RequesterUUID: requesterUUIDStr,
		RequestIP:     c.ClientIP(),
	})
	if err != nil {
		if errors.Is(err, errNoConnectedExecClients) {
			api.RespondError(c, 400, err.Error())
			return
		}
		api.RespondError(c, 500, "Failed to create task: "+err.Error())
		return
	}

	response := gin.H{
		"task_id":         dispatchResult.TaskID,
		"clients":         dispatchResult.DispatchedClients,
		"offline_clients": dispatchResult.OfflineClients,
		"risk_level":      dispatchResult.RiskLevel,
	}
	if req.Reason != "" {
		response["reason"] = req.Reason
	}
	if len(dispatchResult.FailedClients) > 0 {
		response["failed_clients"] = dispatchResult.FailedClients
	}
	if len(dispatchResult.DispatchedClients) == 0 {
		response["warning"] = "Task created but dispatch failed for all online clients"
	}
	api.RespondSuccess(c, response)
}

// func contain(clients []string, uuid string) bool {
// 	for _, client := range clients {
// 		if client == uuid {
// 			return true
// 		}
// 	}
// 	return false
// }
