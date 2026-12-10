package log

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestGetLogsAppliesFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := dbcore.GetDBInstance()
	suffix := fmt.Sprintf("log-filter-%d", time.Now().UnixNano())
	records := []models.Log{
		{
			IP:      "10.0.0.11",
			UUID:    "admin-" + suffix,
			Message: "exec task created: task_id=task-1 requested=1 dispatched=1 failed=0 offline=0",
			MsgType: "warn",
		},
		{
			IP:      "10.0.0.12",
			UUID:    "client-" + suffix,
			Message: "request terminal: id=terminal-1, client=node-a",
			MsgType: "terminal",
		},
		{
			IP:      "10.0.0.13",
			UUID:    "admin-" + suffix,
			Message: "logged in (password)",
			MsgType: "login",
		},
	}

	createdIDs := make([]uint, 0, len(records))
	for _, record := range records {
		if err := db.Create(&record).Error; err != nil {
			t.Fatalf("failed to create audit log fixture: %v", err)
		}
		createdIDs = append(createdIDs, record.ID)
	}
	defer func() {
		_ = db.Where("id IN ?", createdIDs).Delete(&models.Log{}).Error
	}()

	router := gin.New()
	router.GET("/logs", GetLogs)

	search := url.Values{
		"page":     []string{"1"},
		"limit":    []string{"10"},
		"msg_type": []string{"TERMINAL"},
		"uuid":     []string{"client-" + suffix},
		"keyword":  []string{"request terminal"},
	}
	req, _ := http.NewRequest(http.MethodGet, "/logs?"+search.Encode(), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 response, got %d: %s", w.Code, w.Body.String())
	}

	var response struct {
		Status string `json:"status"`
		Data   struct {
			Logs  []models.Log `json:"logs"`
			Total int64        `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if response.Status != "success" {
		t.Fatalf("expected success response, got %#v", response)
	}
	if response.Data.Total != 1 {
		t.Fatalf("expected filtered total to be 1, got %d", response.Data.Total)
	}
	if len(response.Data.Logs) != 1 {
		t.Fatalf("expected one filtered log, got %#v", response.Data.Logs)
	}
	if response.Data.Logs[0].MsgType != "terminal" {
		t.Fatalf("expected terminal log to be returned, got %#v", response.Data.Logs[0])
	}
	if response.Data.Logs[0].UUID != "client-"+suffix {
		t.Fatalf("expected uuid filter to match inserted log, got %#v", response.Data.Logs[0])
	}
}

// review-2026-12-10: GetLogs caps page <= 100000, avoids echoing raw query params
// in 400 errors, and escapes SQL LIKE wildcards (% / _ / \) in filters.
func TestGetLogsCapsPageSanitizesErrorsAndEscapesLikeWildcards(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	suffix := fmt.Sprintf("like-esc-%d", time.Now().UnixNano())

	literal := models.Log{IP: "10.0.0.1", UUID: "u-" + suffix, Message: "100%_literal_" + suffix, MsgType: "info"}
	nonLiteral := models.Log{IP: "10.0.0.2", UUID: "u-" + suffix, Message: "100Xliteral_" + suffix, MsgType: "info"}
	if err := db.Create(&literal).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&nonLiteral).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Where("id IN ?", []uint{literal.ID, nonLiteral.ID}).Delete(&models.Log{}).Error
	})

	router := gin.New()
	router.GET("/logs", GetLogs)

	// 1. Page overflow cap (> 100000) -> 400 without echoing raw param.
	wPage := httptest.NewRecorder()
	router.ServeHTTP(wPage, httptest.NewRequest(http.MethodGet, "/logs?page=100001", nil))
	if wPage.Code != http.StatusBadRequest || strings.Contains(wPage.Body.String(), "100001") {
		t.Fatalf("page overflow: status=%d body=%s", wPage.Code, wPage.Body.String())
	}

	// 2. Invalid limit does not echo raw param.
	wLimit := httptest.NewRecorder()
	router.ServeHTTP(wLimit, httptest.NewRequest(http.MethodGet, "/logs?limit=%3Cscript%3E", nil))
	if wLimit.Code != http.StatusBadRequest || strings.Contains(wLimit.Body.String(), "<script>") {
		t.Fatalf("bad limit echoed input: status=%d body=%s", wLimit.Code, wLimit.Body.String())
	}

	// 3. LIKE wildcards (% and _) match only the literal row, not "100Xliteral_".
	q := url.Values{
		"uuid":    []string{"u-" + suffix},
		"keyword": []string{"100%_literal_" + suffix},
	}
	wLike := httptest.NewRecorder()
	router.ServeHTTP(wLike, httptest.NewRequest(http.MethodGet, "/logs?"+q.Encode(), nil))
	if wLike.Code != http.StatusOK {
		t.Fatalf("like filter status=%d body=%s", wLike.Code, wLike.Body.String())
	}
	var resp struct {
		Data struct {
			Logs  []models.Log `json:"logs"`
			Total int64        `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wLike.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Total != 1 || len(resp.Data.Logs) != 1 || resp.Data.Logs[0].ID != literal.ID {
		t.Fatalf("expected LIKE wildcards escaped to match only literal row, got total=%d logs=%+v", resp.Data.Total, resp.Data.Logs)
	}
}
