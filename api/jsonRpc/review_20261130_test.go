package jsonRpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/rpc"
	"github.com/wait/wait/utils/streamlimit"
	"github.com/wait/wait/ws"
)

// review-2026-11-30 P1-9: getPingStatsForClients short-circuits on empty
// pingTasks, caches empty maps for unassigned nodes, batches queries in chunks
// of 30, and caches a short negative backoff on DB errors.
func TestGetPingStatsForClientsShortCircuitBatchingAndBackoff(t *testing.T) {
	pingStatsCache.Flush()
	t.Cleanup(pingStatsCache.Flush)

	var queryCalls [][]string
	var returnErr error
	prevQuery := queryPingRecordsByClients
	queryPingRecordsByClients = func(uuids []string, start, end time.Time) ([]models.PingRecord, error) {
		copied := append([]string(nil), uuids...)
		queryCalls = append(queryCalls, copied)
		if returnErr != nil {
			return nil, returnErr
		}
		var recs []models.PingRecord
		for _, id := range uuids {
			recs = append(recs, models.PingRecord{
				Client: id,
				TaskId: 1,
				Time:   models.FromTime(end.Add(-time.Minute)),
				Value:  20,
			})
		}
		return recs, nil
	}
	t.Cleanup(func() { queryPingRecordsByClients = prevQuery })

	// 1. Short-circuit when len(pingTasks) == 0 -> 0 DB calls.
	if res := getPingStatsForClients([]string{"node-a", "node-b"}, nil); res != nil {
		t.Fatalf("expected nil result when pingTasks empty, got %v", res)
	}
	if len(queryCalls) != 0 {
		t.Fatalf("expected 0 DB queries when pingTasks empty, got %d", len(queryCalls))
	}

	// 2. Unassigned nodes never trigger DB queries and are cached as empty maps.
	tasks := []models.PingTask{{Id: 1, Name: "t1", Clients: models.StringArray{"assigned-1"}}}
	res := getPingStatsForClients([]string{"unassigned-1", "unassigned-2"}, tasks)
	if len(queryCalls) != 0 {
		t.Fatalf("expected 0 DB queries for unassigned nodes, got %d", len(queryCalls))
	}
	if len(res["unassigned-1"]) != 0 || len(res["unassigned-2"]) != 0 {
		t.Fatalf("expected empty maps for unassigned nodes, got %v", res)
	}
	// Second call hits cache and still makes 0 DB queries.
	_ = getPingStatsForClients([]string{"unassigned-1", "unassigned-2"}, tasks)
	if len(queryCalls) != 0 {
		t.Fatalf("expected cached unassigned nodes to make 0 DB queries, got %d", len(queryCalls))
	}

	// 3. Batching 65 assigned UUIDs -> 3 batches of sizes 30, 30, 5.
	pingStatsCache.Flush()
	manyUUIDs := make([]string, 65)
	for i := range manyUUIDs {
		manyUUIDs[i] = fmt.Sprintf("node-%03d", i)
	}
	manyTasks := []models.PingTask{{Id: 1, Name: "batch-task", Clients: models.StringArray(manyUUIDs)}}
	batchRes := getPingStatsForClients(manyUUIDs, manyTasks)
	if len(queryCalls) != 3 {
		t.Fatalf("expected 3 DB batches for 65 UUIDs (30+30+5), got %d calls", len(queryCalls))
	}
	if len(queryCalls[0]) != 30 || len(queryCalls[1]) != 30 || len(queryCalls[2]) != 5 {
		t.Fatalf("unexpected batch sizes: %d, %d, %d", len(queryCalls[0]), len(queryCalls[1]), len(queryCalls[2]))
	}
	if len(batchRes) != 65 || batchRes["node-064"]["1"].Avg != 20 {
		t.Fatalf("unexpected batch stats: len=%d node-064=%+v", len(batchRes), batchRes["node-064"])
	}

	// 4. Negative backoff cache on DB error prevents repeated cache-miss storms.
	pingStatsCache.Flush()
	queryCalls = nil
	returnErr = errors.New("too many rows")
	errTasks := []models.PingTask{{Id: 1, Name: "err-task", Clients: models.StringArray{"err-node"}}}
	_ = getPingStatsForClients([]string{"err-node"}, errTasks)
	if len(queryCalls) != 1 {
		t.Fatalf("expected 1 DB query on initial error, got %d", len(queryCalls))
	}
	// Immediate second call must hit negative backoff cache -> 0 additional DB queries.
	_ = getPingStatsForClients([]string{"err-node"}, errTasks)
	if len(queryCalls) != 1 {
		t.Fatalf("expected negative backoff cache to suppress retry storm, got %d queries", len(queryCalls))
	}
}

// review-2026-11-30 N23: concurrent callers after TTL expiry coalesce into a
// single refreshSnapshotAux execution (both success and error paths).
func TestSnapshotAuxSingleflightCoalescesConcurrentRefreshes(t *testing.T) {
	resetAux := func() {
		snapshotAuxMu.Lock()
		snapshotHiddenMap = nil
		snapshotClientMap = nil
		snapshotPingTasks = nil
		snapshotAuxExpiresAt = time.Time{}
		snapshotAuxInFlight = nil
		snapshotAuxMu.Unlock()
	}
	resetAux()
	t.Cleanup(resetAux)

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	prev := refreshSnapshotAuxFn
	refreshSnapshotAuxFn = func() error {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		snapshotAuxMu.Lock()
		snapshotHiddenMap = map[string]bool{"hid": true}
		snapshotClientMap = map[string]models.Client{}
		snapshotPingTasks = nil
		snapshotAuxExpiresAt = time.Now().Add(time.Minute)
		snapshotAuxMu.Unlock()
		return nil
	}
	t.Cleanup(func() { refreshSnapshotAuxFn = prev })

	const n = 12
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			hidden, _, _, err := snapshotAux()
			if err != nil {
				t.Errorf("unexpected snapshotAux error: %v", err)
			}
			if !hidden["hid"] {
				t.Errorf("expected hidden map populated by singleflight refresh")
			}
		}()
	}

	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce %d callers into 1 refresh, got %d", n, got)
	}
}

// review-2026-11-30 P2-3 & P2-7: buildLatestStatusSnapshot sanitizes auxErr.Error()
// and buildAndCacheSnapshotBytes clears stale cached bytes on fail-closed.
func TestBuildLatestStatusSnapshotSanitizesErrorAndClearsStaleBroadcastCache(t *testing.T) {
	snapshotAuxMu.Lock()
	snapshotHiddenMap = nil
	snapshotAuxExpiresAt = time.Time{}
	snapshotAuxInFlight = nil
	snapshotAuxMu.Unlock()

	snapshotBytesMu.Lock()
	snapshotBytesLatest["guest"] = []byte(`{"stale":true}`)
	snapshotBytesMu.Unlock()

	prev := refreshSnapshotAuxFn
	refreshSnapshotAuxFn = func() error {
		return errors.New("sqlite internal path /var/lib/wait/secret.db locked")
	}
	t.Cleanup(func() {
		refreshSnapshotAuxFn = prev
		snapshotAuxMu.Lock()
		snapshotHiddenMap = nil
		snapshotAuxExpiresAt = time.Time{}
		snapshotAuxMu.Unlock()
		snapshotBytesMu.Lock()
		delete(snapshotBytesLatest, "guest")
		snapshotBytesMu.Unlock()
	})

	_, jerr := buildLatestStatusSnapshot("guest")
	if jerr == nil {
		t.Fatal("expected fail-closed error for guest when aux refresh fails")
	}
	if jerr.Data != nil {
		t.Fatalf("expected raw auxErr to be sanitized (Data == nil), got %#v", jerr.Data)
	}

	raw := buildAndCacheSnapshotBytes("guest")
	if raw != nil {
		t.Fatalf("expected nil broadcast frame on fail-closed, got %q", string(raw))
	}
	snapshotBytesMu.Lock()
	cached := snapshotBytesLatest["guest"]
	snapshotBytesMu.Unlock()
	if cached != nil {
		t.Fatalf("expected snapshotBytesLatest[guest] cleared on fail-closed, got %q", string(cached))
	}
}

// review-2026-11-30 P2-3: common:getRecords type=ping with task_id must filter
// hidden node UUIDs from task["clients"] for non-admin callers.
func TestGetRecordsPingFiltersHiddenClientsFromTaskInfo(t *testing.T) {
	db := dbcore.GetDBInstance()
	pubUUID, _, err := clients.CreateClientWithName("rpc-ping-pub")
	if err != nil {
		t.Fatal(err)
	}
	hidUUID, _, err := clients.CreateClientWithName("rpc-ping-hid")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clients.DeleteClient(pubUUID)
		_ = clients.DeleteClient(hidUUID)
	})
	if err := db.Model(&models.Client{}).Where("uuid = ?", hidUUID).Update("hidden", true).Error; err != nil {
		t.Fatal(err)
	}
	clients.InvalidateClientCache()

	pt := models.PingTask{
		Name:     "review-hidden-filter",
		Type:     "icmp",
		Target:   "1.1.1.1",
		Interval: 60,
		Clients:  models.StringArray{pubUUID, hidUUID},
	}
	if err := db.Create(&pt).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Delete(&pt).Error })

	req := rpc.NewRequest(1, "common:getRecords", map[string]any{
		"type":    "ping",
		"task_id": int(pt.Id),
		"hours":   1,
	})

	guestResp, jerr := getRecords(rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{Permission: "guest"}), req)
	if jerr != nil {
		t.Fatalf("guest getRecords: %v", jerr)
	}
	guestPayload := mustDecodeJSONRPCValue(t, guestResp)
	guestTasks := guestPayload["tasks"].([]any)
	if len(guestTasks) != 1 {
		t.Fatalf("expected 1 task in response, got %d", len(guestTasks))
	}
	guestClients := guestTasks[0].(map[string]any)["clients"].([]any)
	if len(guestClients) != 1 || guestClients[0] != pubUUID {
		t.Fatalf("hidden node UUID leaked to guest in task.clients: %v", guestClients)
	}

	adminResp, jerr := getRecords(rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{Permission: "admin"}), req)
	if jerr != nil {
		t.Fatalf("admin getRecords: %v", jerr)
	}
	adminPayload := mustDecodeJSONRPCValue(t, adminResp)
	adminClients := adminPayload["tasks"].([]any)[0].(map[string]any)["clients"].([]any)
	if len(adminClients) != 2 {
		t.Fatalf("expected admin to see both clients, got %v", adminClients)
	}
}

// review-2026-11-30 P2-7: verify queuedRPCWriter isolates pushes from RPC
// responses (latest-wins coalescing + independent incident slot), never charges
// quota on a full queue, and suppresses false quota logs after lease release.
func TestQueuedRPCWriterPushIsolationQuotaAndDisconnect(t *testing.T) {
	// 1. Pushes coalesce via latest-wins and never fill w.ch or overwrite incidentPush.
	serverConn, clientConn := startWSPair(t)
	writer := newQueuedRPCWriter(ws.NewSafeConn(serverConn), 2)
	defer writer.close()

	// Enqueue an RPC response alongside dashboard + incident pushes.
	if !writer.enqueue(map[string]any{"jsonrpc": "2.0", "id": 1, "result": "ok"}) {
		t.Fatal("expected RPC response enqueue to succeed")
	}
	if !writer.enqueuePush([]byte(`{"jsonrpc":"2.0","method":"dashboard:update","params":{"v":1}}`)) {
		t.Fatal("expected dashboard push 1 to succeed")
	}
	if !writer.enqueueIncidentPush([]byte(`{"jsonrpc":"2.0","method":"incident:changed","params":{"changed":true}}`)) {
		t.Fatal("expected incident push to succeed")
	}

	gotRPC, gotDash, gotInc := false, false, false
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 3; i++ {
		_, data, err := clientConn.ReadMessage()
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["result"] == "ok" {
			gotRPC = true
		}
		if m["method"] == dashboardMethodName {
			gotDash = true
		}
		if m["method"] == incidentMethodName {
			gotInc = true
		}
	}
	if !gotRPC || !gotDash || !gotInc {
		t.Fatalf("expected rpc=%v dash=%v inc=%v all true", gotRPC, gotDash, gotInc)
	}

	// 2. Full response queue must NOT charge response-byte quota.
	limiter := streamlimit.New(streamlimit.Limits{
		MaxConnectionsGlobal:          2,
		MaxConnectionsPerKey:          1,
		MaxResponseBytesPerConnection: 100,
	})
	lease, ok := limiter.Acquire("192.0.2.9")
	if !ok {
		t.Fatal("acquire lease")
	}
	defer lease.Release()

	// Build a writer whose consumer loop is stopped? No — build one with a
	// non-draining channel directly to test enqueue capacity check deterministically.
	fullWriter := &queuedRPCWriter{
		ch:         make(chan []byte, 1),
		quota:      lease,
		pushNotify: make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	close(fullWriter.done)
	// Fill queue with 1 item directly (quota still has all 100 bytes).
	fullWriter.ch <- []byte("existing")
	// Enqueueing a 60-byte payload while queue is full must return false WITHOUT charging quota.
	if fullWriter.enqueue(strings.Repeat("a", 60)) {
		t.Fatal("expected enqueue on full queue to fail")
	}
	// Quota must still have all 100 bytes available (allowing a 100-byte debit).
	if !lease.AllowResponseBytes(100) {
		t.Fatal("full queue erroneously charged response-byte quota")
	}

	// 3. Released lease on normal disconnect must NOT emit false quota-exceeded log.
	var quotaLogs atomic.Int32
	prevLog := logRPCQuotaExceeded
	logRPCQuotaExceeded = func(string) { quotaLogs.Add(1) }
	t.Cleanup(func() { logRPCQuotaExceeded = prevLog })

	lease2, ok := limiter.Acquire("192.0.2.10")
	if !ok {
		t.Fatal("acquire lease2")
	}
	lease2.Release() // simulate normal disconnect releasing lease first
	disconnectedWriter := &queuedRPCWriter{
		ch:         make(chan []byte, 2),
		quota:      lease2,
		pushNotify: make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	close(disconnectedWriter.done)
	if disconnectedWriter.enqueue(map[string]string{"ok": "late"}) {
		t.Fatal("expected enqueue with released lease to return false")
	}
	if got := quotaLogs.Load(); got != 0 {
		t.Fatalf("expected 0 false quota logs on released lease, got %d", got)
	}
}

// review-2026-11-30 P2-7: OnRpcRequest early return when !authorized() must
// close the upgraded WebSocket connection instead of leaking its FD.
func TestOnRpcRequestClosesWebSocketWhenAuthorizationFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	r := gin.New()
	r.GET("/api/rpc2", func(c *gin.Context) {
		// RoleAdmin with a non-existent session token -> NewStreamAuthorization
		// returns authorized() == false after upgrade.
		c.Set("role", api.RoleAdmin)
		c.Set("session", "revoked-session-token-for-fd-test")
		c.Set("uuid", "revoked-admin-uuid")
		OnRpcRequest(c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/rpc2"
	cc, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer cc.Close()

	// Server must promptly close the socket on !authorized() instead of keeping it open.
	_ = cc.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := cc.ReadMessage(); err == nil {
		t.Fatal("expected server to close WebSocket on failed authorization")
	}
}

// review-2026-11-30 N24: buildContextMeta reuses IdentityMiddleware's verified
// c.Get("uuid") without re-querying sessions table, and getMe lazily loads the
// User profile via loadUserByUUID.
func TestBuildContextMetaReusesVerifiedUUIDAndGetMeLoadsLazily(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var sessionQueries atomic.Int32
	prevSession := loadUserBySession
	loadUserBySession = func(session string) (models.User, error) {
		sessionQueries.Add(1)
		return models.User{}, errors.New("should not query sessions")
	}
	t.Cleanup(func() { loadUserBySession = prevSession })

	prevByUUID := loadUserByUUID
	loadUserByUUID = func(id string) (models.User, error) {
		if id == "admin-user-uuid-1" {
			return models.User{UUID: id, Username: "alice", TwoFactor: "secret", SSOID: "gh-1", SSOType: "github"}, nil
		}
		return models.User{}, errors.New("not found")
	}
	t.Cleanup(func() { loadUserByUUID = prevByUUID })

	// 1. Cookie-authenticated admin with IdentityMiddleware's c.Set("uuid"):
	// 0 session DB queries in buildContextMeta!
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequest(http.MethodPost, "/api/rpc2", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "valid-cookie"})
	c.Request = req
	c.Set("role", api.RoleAdmin)
	c.Set("uuid", "admin-user-uuid-1")

	meta := buildContextMeta(c, "admin")
	if sessionQueries.Load() != 0 {
		t.Fatalf("expected 0 session DB queries when uuid already in gin context, got %d", sessionQueries.Load())
	}
	if meta.UserUUID != "admin-user-uuid-1" {
		t.Fatalf("expected UserUUID=admin-user-uuid-1, got %q", meta.UserUUID)
	}

	// getMe lazily loads the user profile by UUID.
	resp, jerr := getMe(rpc.NewContextWithMeta(context.Background(), meta), nil)
	if jerr != nil {
		t.Fatalf("getMe: %v", jerr)
	}
	payload := mustDecodeJSONRPCValue(t, resp)
	if payload["username"] != "alice" || payload["2fa_enabled"] != true || payload["uuid"] != "admin-user-uuid-1" {
		t.Fatalf("unexpected getMe profile: %+v", payload)
	}

	// 2. Guest carrying a stale session_token cookie must NOT query sessions table.
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	req2, _ := http.NewRequest(http.MethodPost, "/api/rpc2", nil)
	req2.AddCookie(&http.Cookie{Name: "session_token", Value: "stale-cookie"})
	c2.Request = req2
	c2.Set("role", api.RoleGuest)

	_ = buildContextMeta(c2, "guest")
	if sessionQueries.Load() != 0 {
		t.Fatalf("expected 0 session queries for guest with stale cookie, got %d", sessionQueries.Load())
	}
}
