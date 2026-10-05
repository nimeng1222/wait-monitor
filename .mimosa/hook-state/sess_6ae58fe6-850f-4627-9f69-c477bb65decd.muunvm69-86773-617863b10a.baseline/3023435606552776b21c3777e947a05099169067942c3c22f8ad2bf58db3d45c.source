package client

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestReviewRejectUnassignedPingResult(t *testing.T) {
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("no fixture DB")
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("role", api.RoleClient)
	c.Set("client_uuid", "review-agent")
	body := fmt.Sprintf(`{"task_id":4294967294,"value":-1,"finished_at":%q}`, time.Now().Format(time.RFC3339Nano))
	c.Request = httptest.NewRequest("POST", "/api/clients/ping/result", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	UploadPingResult(c)
	var recordCount, incidentCount int64
	db.Model(&models.PingRecord{}).Where("client = ? AND task_id = ?", "review-agent", uint(4294967294)).Count(&recordCount)
	db.Model(&models.Incident{}).Where("fingerprint = ?", "network:4294967294:review-agent").Count(&incidentCount)
	if w.Code == 200 {
		t.Errorf("unassigned nonexistent task accepted: status=%d ping_records=%d incidents=%d", w.Code, recordCount, incidentCount)
	}
}
