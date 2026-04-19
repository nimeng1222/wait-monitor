package client

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/ws"
)

func clearPostPresenceForTest(uuid string) {
	postPresenceMu.Lock()
	defer postPresenceMu.Unlock()

	if entry, ok := postPresenceStates[uuid]; ok {
		entry.timer.Stop()
		delete(postPresenceStates, uuid)
	}
}

func TestUploadReportUsesAuthenticatedClientUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const authenticatedUUID = "auth-client"
	const bodyUUID = "spoofed-client"
	defer api.Records.Delete(authenticatedUUID)
	defer api.Records.Delete(bodyUUID)
	defer ws.DeleteLatestReport(authenticatedUUID)
	defer ws.DeleteLatestReport(bodyUUID)
	defer clearPostPresenceForTest(authenticatedUUID)

	router := gin.New()
	router.POST("/report", func(c *gin.Context) {
		c.Set("client_uuid", authenticatedUUID)
		UploadReport(c)
	})

	body, err := json.Marshal(common.Report{
		UUID: bodyUUID,
		CPU:  common.CPUReport{Usage: 1},
	})
	if err != nil {
		t.Fatalf("failed to marshal report: %v", err)
	}

	req, _ := http.NewRequest("POST", "/report", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected success, got %d: %s", w.Code, w.Body.String())
	}

	if _, found := api.Records.Get(bodyUUID); found {
		t.Fatalf("expected spoofed body UUID %q to be ignored", bodyUUID)
	}
	raw, found := api.Records.Get(authenticatedUUID)
	if !found {
		t.Fatalf("expected authenticated UUID %q to receive report", authenticatedUUID)
	}
	reports, ok := raw.([]common.Report)
	if !ok || len(reports) != 1 {
		t.Fatalf("expected cached report slice, got %#v", raw)
	}
	if reports[0].UUID != authenticatedUUID {
		t.Fatalf("expected report UUID to be rewritten to authenticated UUID, got %q", reports[0].UUID)
	}

	latest := ws.GetLatestReport()
	if latest[authenticatedUUID] == nil || latest[authenticatedUUID].UUID != authenticatedUUID {
		t.Fatalf("expected latest report to be stored under authenticated UUID, got %#v", latest[authenticatedUUID])
	}
}
