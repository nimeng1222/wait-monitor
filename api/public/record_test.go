package public

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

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
