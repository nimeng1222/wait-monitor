package public

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestReviewNegativeTaskIDRejected(t *testing.T) {
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("no fixture DB")
	}
	t.Cleanup(func() {
		db.Where("client IN ?", []string{"review-node-a", "review-node-b"}).Delete(&models.PingRecord{})
	})
	for _, r := range []models.PingRecord{{Client: "review-node-a", TaskId: 901, Value: 10, Time: models.FromTime(time.Now())}, {Client: "review-node-b", TaskId: 902, Value: 20, Time: models.FromTime(time.Now())}} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/records/ping?task_id=-1&hours=168", nil)
	GetPingRecords(c)
	if w.Code != 400 {
		t.Errorf("negative task ID returned HTTP %d and data from unrelated tasks: %s", w.Code, w.Body.String())
	}
}
func TestReviewPingMinimumIncludesZero(t *testing.T) {
	result := summarizePingTaskRecords([]models.PingRecord{{TaskId: 1, Value: 0}, {TaskId: 1, Value: 10}}, 1, "", nil)
	if result.MinLatency != 0 {
		t.Errorf("minimum of [0,10] was %d", result.MinLatency)
	}
}

// review-2026-09-20 performance baseline for a 1-hour, 10-task node.
func BenchmarkPingBatchNode(b *testing.B) {
	records := make([]models.PingRecord, 36000)
	tasks := make([]models.PingTask, 10)
	for i := range tasks {
		tasks[i] = models.PingTask{Id: uint(i + 1), Clients: models.StringArray{"node"}}
	}
	for i := range records {
		records[i] = models.PingRecord{Client: "node", TaskId: uint(i%10 + 1), Value: i % 200, Time: models.FromTime(time.Unix(int64(i), 0))}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = buildPingBatchNode("node", records, tasks)
	}
}
