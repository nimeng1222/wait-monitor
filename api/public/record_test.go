package public

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestSummarizePingTaskRecordsSkipsHiddenClients(t *testing.T) {
	records := []models.PingRecord{
		{Client: "visible-1", TaskId: 7, Time: models.FromTime(time.Now()), Value: 100},
		{Client: "hidden-1", TaskId: 7, Time: models.FromTime(time.Now()), Value: 10},
		{Client: "visible-1", TaskId: 7, Time: models.FromTime(time.Now()), Value: -1},
		{Client: "visible-2", TaskId: 7, Time: models.FromTime(time.Now()), Value: 200},
		{Client: "visible-2", TaskId: 9, Time: models.FromTime(time.Now()), Value: 5},
	}

	aggregate := summarizePingTaskRecords(records, 7, "", map[string]bool{"hidden-1": true})
	if aggregate.TotalCount != 3 {
		t.Fatalf("expected only visible task samples to be counted, got %d", aggregate.TotalCount)
	}
	if aggregate.MinLatency != 100 {
		t.Fatalf("expected hidden low-latency sample to be excluded, got min %d", aggregate.MinLatency)
	}
	if aggregate.MaxLatency != 200 {
		t.Fatalf("expected max latency 200, got %d", aggregate.MaxLatency)
	}
	if aggregate.AvgLatency != 150 {
		t.Fatalf("expected visible avg latency 150, got %d", aggregate.AvgLatency)
	}
	if aggregate.LossRate < 33.3 || aggregate.LossRate > 33.4 {
		t.Fatalf("expected visible loss rate about 33.33, got %v", aggregate.LossRate)
	}
}

func TestParsePingBatchUUIDsDeduplicatesAndBoundsInput(t *testing.T) {
	got, message := parsePingBatchUUIDs(" node-a,node-b,node-a, ,node-c ")
	if message != "" {
		t.Fatalf("unexpected validation error: %s", message)
	}
	want := []string{"node-a", "node-b", "node-c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}

	tooMany := make([]string, maxPingBatchClients+1)
	for i := range tooMany {
		tooMany[i] = "node-" + strconv.Itoa(i)
	}
	if _, message := parsePingBatchUUIDs(strings.Join(tooMany, ",")); message != "Too many UUIDs" {
		t.Fatalf("expected too-many validation error, got %q", message)
	}
}

func TestBuildPingBatchNodeKeepsLossSamplesAndAssignedTasks(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	records := []models.PingRecord{
		{Client: "node-a", TaskId: 1, Time: models.FromTime(now.Add(-time.Minute)), Value: 42},
		{Client: "node-a", TaskId: 1, Time: models.FromTime(now), Value: -1},
		{Client: "node-b", TaskId: 1, Time: models.FromTime(now), Value: 12},
	}
	tasks := []models.PingTask{
		{Id: 1, Name: "Telecom", Clients: models.StringArray{"node-a"}, Interval: 60},
		{Id: 2, Name: "Unassigned", Clients: models.StringArray{"node-b"}, Interval: 60},
	}

	node := buildPingBatchNode("node-a", records, tasks)
	if len(node.Records) != 2 || node.Records[1].Value != -1 {
		t.Fatalf("expected both latency and loss samples, got %#v", node.Records)
	}
	if len(node.Tasks) != 1 || node.Tasks[0].Name != "Telecom" {
		t.Fatalf("expected only assigned task, got %#v", node.Tasks)
	}
	if node.Tasks[0].Loss != 50 {
		t.Fatalf("expected 50%% loss, got %v", node.Tasks[0].Loss)
	}
}

// review-2026-12-10 M-M6: guest GET /api/records/load caps window at 24h while
// admin retains 168h, and publicHistoryQuerySlots returns 429 when saturated.
func TestGetRecordsByUUIDGuest24HCapAdmin168HCapAndConcurrencyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origRecs := getRecordsByClientAndTime
	origGPU := getGPURecordsByClientAndTime
	t.Cleanup(func() {
		getRecordsByClientAndTime = origRecs
		getGPURecordsByClientAndTime = origGPU
	})

	var observedWindow time.Duration
	getRecordsByClientAndTime = func(uuid string, start, end time.Time) ([]models.Record, error) {
		observedWindow = end.Sub(start)
		return []models.Record{}, nil
	}
	getGPURecordsByClientAndTime = func(uuid string, start, end time.Time) ([]models.GPURecord, error) {
		return nil, nil
	}

	// Guest requesting 168h must be clamped to 24h.
	rGuest := gin.New()
	rGuest.GET("/api/records/load", GetRecordsByUUID)
	wGuest := httptest.NewRecorder()
	rGuest.ServeHTTP(wGuest, httptest.NewRequest(http.MethodGet, "/api/records/load?uuid=pub-node&hours=168", nil))
	if wGuest.Code != http.StatusOK {
		t.Fatalf("guest load query failed: %d %s", wGuest.Code, wGuest.Body.String())
	}
	if observedWindow < 23*time.Hour || observedWindow > 25*time.Hour {
		t.Fatalf("expected guest window clamped to 24h, got %v", observedWindow)
	}

	// Admin requesting 168h retains full 168h window.
	rAdmin := gin.New()
	rAdmin.Use(func(c *gin.Context) { c.Set("role", api.RoleAdmin); c.Next() })
	rAdmin.GET("/api/records/load", GetRecordsByUUID)
	wAdmin := httptest.NewRecorder()
	rAdmin.ServeHTTP(wAdmin, httptest.NewRequest(http.MethodGet, "/api/records/load?uuid=pub-node&hours=168", nil))
	if wAdmin.Code != http.StatusOK {
		t.Fatalf("admin load query failed: %d %s", wAdmin.Code, wAdmin.Body.String())
	}
	if observedWindow < 167*time.Hour || observedWindow > 169*time.Hour {
		t.Fatalf("expected admin window 168h, got %v", observedWindow)
	}

	// Saturate concurrency semaphore -> 429 Too Many Requests.
	for i := 0; i < cap(publicHistoryQuerySlots); i++ {
		publicHistoryQuerySlots <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(publicHistoryQuerySlots); i++ {
			<-publicHistoryQuerySlots
		}
	}()
	wBusy := httptest.NewRecorder()
	rGuest.ServeHTTP(wBusy, httptest.NewRequest(http.MethodGet, "/api/records/load?uuid=pub-node&hours=1", nil))
	if wBusy.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when history slots saturated, got %d", wBusy.Code)
	}
}

// review-2026-12-10: GetPublicPingTasks omits tasks whose non-empty client list
// contains exclusively hidden nodes for guest callers while keeping them for admins.
func TestGetPublicPingTasksFiltersHiddenOnlyTasksForGuests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	hiddenUUID := "ping-task-hidden-only-node"
	visibleUUID := "ping-task-visible-node"
	if err := db.Create(&models.Client{UUID: hiddenUUID, Token: "tok-h", Name: "hidden", Hidden: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Client{UUID: visibleUUID, Token: "tok-v", Name: "visible", Hidden: false}).Error; err != nil {
		t.Fatal(err)
	}
	clients.InvalidateClientCache()
	hiddenOnlyTask := models.PingTask{Name: "HiddenOnlyTask", Clients: models.StringArray{hiddenUUID}, Type: "icmp", Target: "1.1.1.1", Interval: 60}
	mixedTask := models.PingTask{Name: "MixedTask", Clients: models.StringArray{hiddenUUID, visibleUUID}, Type: "icmp", Target: "8.8.8.8", Interval: 60}
	if err := db.Create(&hiddenOnlyTask).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&mixedTask).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Unscoped().Delete(&models.PingTask{}, "id IN ?", []uint{hiddenOnlyTask.Id, mixedTask.Id})
		db.Unscoped().Delete(&models.Client{}, "uuid IN ?", []string{hiddenUUID, visibleUUID})
		clients.InvalidateClientCache()
	})

	rGuest := gin.New()
	rGuest.GET("/api/ping", GetPublicPingTasks)
	w := httptest.NewRecorder()
	rGuest.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var env struct {
		Data []PublicPingTask `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	foundMixed := false
	for _, task := range env.Data {
		if task.Id == hiddenOnlyTask.Id {
			t.Fatalf("hidden-only ping task leaked to guest: %+v", task)
		}
		if task.Id == mixedTask.Id {
			foundMixed = true
			if len(task.Clients) != 1 || task.Clients[0] != visibleUUID {
				t.Fatalf("expected mixed task to contain only visible UUID, got %v", task.Clients)
			}
		}
	}
	if !foundMixed {
		t.Fatal("expected mixed ping task to be visible to guest")
	}
}
