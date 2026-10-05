package client

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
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

func TestUploadReportUsesSharedValidationAndQuota(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetReportCacheForTest(t)
	originalAdmission := reportAdmission
	reportAdmission = newReportAdmissionController(reportQuotaLimits{1, 10, 1 << 20, 10 << 20}, time.Now)
	t.Cleanup(func() { reportAdmission = originalAdmission })

	const clientUUID = "rest-quota-client"
	router := gin.New()
	router.POST("/report", func(c *gin.Context) {
		c.Set("client_uuid", clientUUID)
		UploadReport(c)
	})

	invalidReq := httptest.NewRequest(http.MethodPost, "/report", strings.NewReader(`{"cpu":{"usage":101}}`))
	invalidResp := httptest.NewRecorder()
	router.ServeHTTP(invalidResp, invalidReq)
	if invalidResp.Code != http.StatusBadRequest {
		t.Fatalf("invalid report status=%d body=%s", invalidResp.Code, invalidResp.Body.String())
	}

	validBody := `{"cpu":{"usage":1}}`
	firstReq := httptest.NewRequest(http.MethodPost, "/report", strings.NewReader(validBody))
	firstResp := httptest.NewRecorder()
	router.ServeHTTP(firstResp, firstReq)
	if firstResp.Code != http.StatusTooManyRequests {
		// The invalid authenticated report above consumes the per-second sample
		// budget, so the next frame must be throttled before parsing/storage.
		t.Fatalf("quota status=%d body=%s", firstResp.Code, firstResp.Body.String())
	}
	if firstResp.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on report quota response")
	}
}

func TestWebSocketReportQuotaPolicyClosesWithTryAgainLater(t *testing.T) {
	message, closeCode, closeConnection := websocketReportRejection(quotaError("per-node", "sample-rate"))
	if message != "Report quota exceeded" || closeCode != websocket.CloseTryAgainLater || !closeConnection {
		t.Fatalf("unexpected quota policy: message=%q code=%d close=%v", message, closeCode, closeConnection)
	}
	message, closeCode, closeConnection = websocketReportRejection(common.ErrInvalidReport)
	if message != "Invalid report" || closeCode != 0 || closeConnection {
		t.Fatalf("unexpected validation policy: message=%q code=%d close=%v", message, closeCode, closeConnection)
	}
}

func TestReportPendingAdmissionEnforcesTokenIPAndGlobalLimits(t *testing.T) {
	admission := newReportPendingAdmission(2, 1, 2)
	releaseA, ok := admission.acquire("token-a", "192.0.2.1")
	if !ok {
		t.Fatal("expected first pending connection")
	}
	if _, ok := admission.acquire("token-a", "192.0.2.2"); ok {
		t.Fatal("expected per-token pending limit")
	}
	releaseB, ok := admission.acquire("token-b", "192.0.2.1")
	if !ok {
		t.Fatal("expected second token on same IP within IP limit")
	}
	if _, ok := admission.acquire("token-c", "192.0.2.2"); ok {
		t.Fatal("expected global pending limit")
	}

	releaseA()
	releaseA()
	if releaseC, ok := admission.acquire("token-c", "192.0.2.2"); !ok {
		t.Fatal("expected released pending lease to be reusable")
	} else {
		releaseC()
	}
	releaseB()
}

func TestWebSocketReportRequiresInitialFrameBeforeDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalDeadline := reportHandshakeDeadline
	reportHandshakeDeadline = 50 * time.Millisecond
	t.Cleanup(func() { reportHandshakeDeadline = originalDeadline })

	router := gin.New()
	router.GET("/report", func(c *gin.Context) {
		c.Set("client_uuid", "handshake-timeout-client")
		WebSocketReport(c)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/report"
	clientConn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial report websocket: %v", err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })
	_ = clientConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := clientConn.ReadMessage(); err == nil {
		t.Fatal("expected handshake timeout to close the connection")
	}
}
