package public

import (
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
