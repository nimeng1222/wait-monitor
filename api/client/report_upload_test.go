package client

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/ws"
)

func TestHeartbeatIntervalToReadWaitUsesBoundsAndMultiplier(t *testing.T) {
	if got := heartbeatIntervalToReadWait(0); got != defaultReadWait {
		t.Fatalf("expected default read wait %s, got %s", defaultReadWait, got)
	}
	if got := heartbeatIntervalToReadWait(1); got != minReadWait {
		t.Fatalf("expected min read wait %s, got %s", minReadWait, got)
	}
	if got := heartbeatIntervalToReadWait(15); got != 45*time.Second {
		t.Fatalf("expected scaled read wait 45s, got %s", got)
	}
	if got := heartbeatIntervalToReadWait(1000); got != maxReadWait {
		t.Fatalf("expected max read wait %s, got %s", maxReadWait, got)
	}
}

func TestHeartbeatIntervalToReadWaitLargeIntervalNotClampedTo11s(t *testing.T) {
	got := heartbeatIntervalToReadWait(30)
	expected := 90 * time.Second
	if got != expected {
		t.Fatalf("30s heartbeat interval should produce 90s read wait, got %s", got)
	}
	if got <= 11*time.Second {
		t.Fatalf("large heartbeat interval must not be clamped to 11s")
	}
}

func TestHeartbeatIntervalToReadWaitNegativeIntervalFallsBack(t *testing.T) {
	if got := heartbeatIntervalToReadWait(-5); got != defaultReadWait {
		t.Fatalf("expected negative interval to fall back to default %s, got %s", defaultReadWait, got)
	}
}

func TestUploadReportRefreshesPostPresenceWithDynamicReadWait(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const clientUUID = "post-presence-dynamic-test"
	defer api.Records.Delete(clientUUID)
	defer ws.DeleteLatestReport(clientUUID)
	defer clearPostPresenceForTest(clientUUID)

	router := gin.New()
	router.POST("/report", func(c *gin.Context) {
		c.Set("client_uuid", clientUUID)
		UploadReport(c)
	})

	body, _ := json.Marshal(common.Report{
		UUID:              clientUUID,
		CPU:               common.CPUReport{Usage: 1},
		HeartbeatInterval: 30,
	})

	req, _ := http.NewRequest("POST", "/report", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	postPresenceMu.Lock()
	entry, ok := postPresenceStates[clientUUID]
	postPresenceMu.Unlock()
	if !ok {
		t.Fatalf("expected post presence entry to be created")
	}
	if entry.readWait != 90*time.Second {
		t.Fatalf("expected dynamic read wait of 90s for 30s heartbeat, got %s", entry.readWait)
	}
}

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

func TestUploadReportRejectsMissingClientUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	router.POST("/report", UploadReport)

	body, _ := json.Marshal(common.Report{
		UUID: "spoofed-client",
		CPU:  common.CPUReport{Usage: 1},
	})
	req, _ := http.NewRequest(http.MethodPost, "/report", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when client_uuid is missing, got %d: %s", w.Code, w.Body.String())
	}
}
