package clipboard

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	clipboardDB "github.com/wait/wait/database/clipboard"
	"github.com/wait/wait/database/models"
)

var editableClipboardFields = map[string]struct{}{
	"text":   {},
	"name":   {},
	"weight": {},
	"remark": {},
}

func filterEditableClipboardFields(fields map[string]interface{}) (map[string]interface{}, []string) {
	updates := make(map[string]interface{}, len(fields))
	unsupported := make([]string, 0)
	for key, value := range fields {
		if _, ok := editableClipboardFields[key]; !ok {
			unsupported = append(unsupported, key)
			continue
		}
		updates[key] = value
	}
	sort.Strings(unsupported)
	return updates, unsupported
}

// GetClipboard retrieves a clipboard entry by ID
func GetClipboard(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid ID")
		return
	}
	cb, err := clipboardDB.GetClipboardByID(id)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to get clipboard", err)
		return
	}
	api.RespondSuccess(c, cb)
}

const (
	defaultClipboardListLimit = 500
	maxClipboardListLimit     = 500
	maxClipboardListPage      = 100000
)

type createClipboardRequest struct {
	Text   string `json:"text"`
	Name   string `json:"name"`
	Weight int    `json:"weight"`
	Remark string `json:"remark"`
}

// ListClipboard lists clipboard entries with bounded pagination (limit <= 500).
// review-2026-12-10
func ListClipboard(c *gin.Context) {
	limit := defaultClipboardListLimit
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			api.RespondError(c, http.StatusBadRequest, "Invalid limit parameter")
			return
		}
		if parsed > maxClipboardListLimit {
			parsed = maxClipboardListLimit
		}
		limit = parsed
	}
	page := 1
	if rawPage := strings.TrimSpace(c.Query("page")); rawPage != "" {
		parsed, err := strconv.Atoi(rawPage)
		if err != nil || parsed <= 0 || parsed > maxClipboardListPage {
			api.RespondError(c, http.StatusBadRequest, "Invalid page parameter")
			return
		}
		page = parsed
	}

	list, err := clipboardDB.ListClipboard()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to list clipboard", err)
		return
	}
	total := len(list)
	offset := (page - 1) * limit
	var paged []models.Clipboard
	if offset >= total {
		paged = []models.Clipboard{}
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		paged = list[offset:end]
	}
	c.Header("X-Page", strconv.Itoa(page))
	c.Header("X-Limit", strconv.Itoa(limit))
	c.Header("X-Total-Count", strconv.Itoa(total))
	api.RespondSuccess(c, paged)
}

// CreateClipboard creates a new clipboard entry
func CreateClipboard(c *gin.Context) {
	// review-2026-12-10: verify requester identity BEFORE DB mutation and bind an explicit DTO.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var input createClipboardRequest
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request", err)
		return
	}
	entry := models.Clipboard{
		Text:   input.Text,
		Name:   input.Name,
		Weight: input.Weight,
		Remark: input.Remark,
	}
	if err := clipboardDB.CreateClipboard(&entry); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create clipboard", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "create clipboard:"+strconv.Itoa(entry.Id), "info")
	api.RespondSuccess(c, entry)
}

// UpdateClipboard updates an existing clipboard entry
func UpdateClipboard(c *gin.Context) {
	// review-2026-12-10: verify requester identity BEFORE DB mutation.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid ID")
		return
	}
	var fields map[string]interface{}
	if err := c.ShouldBindJSON(&fields); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request", err)
		return
	}
	updates, unsupported := filterEditableClipboardFields(fields)
	if len(unsupported) > 0 {
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("Unsupported clipboard fields: %s", strings.Join(unsupported, ", ")))
		return
	}
	if len(updates) == 0 {
		api.RespondError(c, http.StatusBadRequest, "No editable clipboard fields provided")
		return
	}
	if err := clipboardDB.UpdateClipboardFields(id, updates); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to update clipboard", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "update clipboard:"+strconv.Itoa(id), "info")
	api.RespondSuccess(c, nil)
}

// DeleteClipboard deletes a clipboard entry
func DeleteClipboard(c *gin.Context) {
	// review-2026-12-10: verify requester identity BEFORE DB mutation.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid ID")
		return
	}
	if err := clipboardDB.DeleteClipboard(id); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to delete clipboard", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "delete clipboard:"+strconv.Itoa(id), "warn")
	api.RespondSuccess(c, nil)
}

// BatchDeleteClipboard deletes multiple clipboard entries
func BatchDeleteClipboard(c *gin.Context) {
	// review-2026-12-10: verify requester identity BEFORE DB mutation.
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req struct {
		IDs []int `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request", err)
		return
	}
	if len(req.IDs) == 0 {
		api.RespondError(c, http.StatusBadRequest, "IDs cannot be empty")
		return
	}
	if err := clipboardDB.DeleteClipboardBatch(req.IDs); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to batch delete clipboard", err)
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "batch delete clipboard: "+strconv.Itoa(len(req.IDs))+" items", "warn")
	api.RespondSuccess(c, nil)
}
