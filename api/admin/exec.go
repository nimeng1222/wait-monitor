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
	maxExecActionBytes         = 128
	maxExecReasonBytes         = 512
	maxExecConfirmPhraseBytes  = 128
	execCommandPreviewLimit    = 96
	execAuditClientPreviewSize = 5
	execReasonPreviewLimit     = 96
	minExecReasonRunes         = 8
	execRiskLevelNormal        = "normal"
	execRiskLevelHigh          = "high"
	execHighRiskConfirmPhrase  = "EXECUTE HIGH RISK"
	execActionSystemInfo       = "system_info"
	execActionProcessList      = "process_list"
	execActionNetworkStatus    = "network_status"
	execActionUninstallAgent   = "uninstall_wait_agent"
)

var (
	errNoConnectedExecClients     = errors.New("no clients connected")
	errNoSuccessfulExecDispatches = errors.New("failed to dispatch command to any connected clients")
)

type execMessageWriter interface {
	WriteMessage(messageType int, data []byte) error
}

type execTaskPayload struct {
	Action string   `json:"action"`
	Args   []string `json:"args,omitempty"`
}

type execActionSpec struct {
	Action    string
	RiskLevel string
}

type execDispatchRequest struct {
	Command       string
	Payload       execTaskPayload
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
	execSupportedActions = map[string]execActionSpec{
		execActionSystemInfo: {
			Action:    execActionSystemInfo,
			RiskLevel: execRiskLevelNormal,
		},
		execActionProcessList: {
			Action:    execActionProcessList,
			RiskLevel: execRiskLevelNormal,
		},
		execActionNetworkStatus: {
			Action:    execActionNetworkStatus,
			RiskLevel: execRiskLevelNormal,
		},
		execActionUninstallAgent: {
			Action:    execActionUninstallAgent,
			RiskLevel: execRiskLevelHigh,
		},
	}
)

func normalizeExecRequest(action string, clients []string) (execActionSpec, []string, error) {
	normalizedAction := strings.ToLower(strings.TrimSpace(action))
	if normalizedAction == "" {
		return execActionSpec{}, nil, fmt.Errorf("action is required")
	}
	if len([]byte(normalizedAction)) > maxExecActionBytes {
		return execActionSpec{}, nil, fmt.Errorf("action exceeds %d bytes", maxExecActionBytes)
	}
	actionSpec, ok := execSupportedActions[normalizedAction]
	if !ok || actionSpec.Action == execActionUninstallAgent {
		return execActionSpec{}, nil, fmt.Errorf("unsupported exec action %q", normalizedAction)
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
		return execActionSpec{}, nil, fmt.Errorf("at least one client is required")
	}

	return actionSpec, normalizedClients, nil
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
			Message string   `json:"message"`
			Action  string   `json:"action"`
			Args    []string `json:"args,omitempty"`
			TaskId  string   `json:"task_id"`
		}
		send.Message = "exec"
		send.Action = req.Payload.Action
		send.Args = req.Payload.Args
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

func Exec(c *gin.Context) {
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
		Action  string   `json:"action" binding:"required"`
		Clients []string `json:"clients" binding:"required"`
		Reason  string   `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid or missing request body", err)
		return
	}
	actionSpec, normalizedClients, err := normalizeExecRequest(req.Action, req.Clients)
	if err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	req.Clients = normalizedClients

	normalizedReason, err := normalizeExecReason(req.Reason)
	if err != nil {
		api.RespondErrorInternal(c, 400, "Invalid request body", err)
		return
	}
	req.Reason = normalizedReason
	requesterUUIDStr := api.RequesterUUIDFromContext(c)
	if requesterUUIDStr == "" {
		execAudit(c.ClientIP(), "", "exec request rejected: missing requester identity", "warn")
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	dispatchResult, err := dispatchExecTask(execDispatchRequest{
		Command:       actionSpec.Action,
		Payload:       execTaskPayload{Action: actionSpec.Action},
		Clients:       req.Clients,
		Reason:        req.Reason,
		RiskLevel:     actionSpec.RiskLevel,
		RequesterUUID: requesterUUIDStr,
		RequestIP:     c.ClientIP(),
	})
	if err != nil {
		if errors.Is(err, errNoConnectedExecClients) {
			api.RespondErrorInternal(c, 400, "No connected clients", err)
			return
		}
		api.RespondErrorInternal(c, 500, "Failed to create task", err)
		return
	}

	response := gin.H{
		"task_id":         dispatchResult.TaskID,
		"action":          actionSpec.Action,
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
