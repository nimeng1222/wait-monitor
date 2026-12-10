package records

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// review-2026-12-10: verify context cancellation and explicit maxRows bounds on
// GetRecordsByClientAndTimeWithContext and GetGPURecordsByClientAndTimeWithContext.
func TestHistoryQueriesWithContextAndBounds(t *testing.T) {
	db := dbcore.GetDBInstance()
	clientID := "review-20261210-ctx-" + uuid.NewString()
	t.Cleanup(func() {
		_ = db.Where("client = ?", clientID).Delete(&models.Record{}).Error
		_ = db.Where("client = ?", clientID).Delete(&models.GPURecord{}).Error
	})

	base := time.Now().Truncate(time.Second).Add(-30 * time.Minute)
	for i := 0; i < 10; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := db.Create(&models.Record{Client: clientID, Time: models.FromTime(ts), Cpu: float32(i)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.GPURecord{Client: clientID, DeviceID: "g0", DeviceIndex: 0, DeviceName: "GPU", Time: models.FromTime(ts), Utilization: float32(i)}).Error; err != nil {
			t.Fatal(err)
		}
	}

	start := base.Add(-time.Minute)
	end := base.Add(20 * time.Minute)

	recs, err := GetRecordsByClientAndTimeWithContext(context.Background(), clientID, start, end, 4)
	if err != nil {
		t.Fatalf("GetRecordsByClientAndTimeWithContext: %v", err)
	}
	if len(recs) != 4 || recs[0].Cpu != 6 || recs[3].Cpu != 9 {
		t.Fatalf("expected latest 4 records (6..9), got len=%d recs=%+v", len(recs), recs)
	}

	gpuRecs, err := GetGPURecordsByClientAndTimeWithContext(context.Background(), clientID, start, end, 3)
	if err != nil {
		t.Fatalf("GetGPURecordsByClientAndTimeWithContext: %v", err)
	}
	if len(gpuRecs) != 3 || gpuRecs[0].Utilization != 7 || gpuRecs[2].Utilization != 9 {
		t.Fatalf("expected latest 3 GPU records (7..9), got len=%d", len(gpuRecs))
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := GetRecordsByClientAndTimeWithContext(cancelledCtx, clientID, start, end, 4); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for records query, got %v", err)
	}
	if _, err := GetGPURecordsByClientAndTimeWithContext(cancelledCtx, clientID, start, end, 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for GPU records query, got %v", err)
	}
}

// review-2026-12-10: verify routine checkpoint uses PASSIVE below threshold and
// escalates to TRUNCATE only when -wal exceeds threshold, plus CheckpointWALTruncate.
func TestWALCheckpointPassiveAndThresholdEscalation(t *testing.T) {
	oldType := flags.DatabaseType
	oldThreshold := walTruncateThresholdBytes
	t.Cleanup(func() {
		flags.DatabaseType = oldType
		walTruncateThresholdBytes = oldThreshold
	})
	flags.DatabaseType = "sqlite"
	walTruncateThresholdBytes = 1024

	db := dbcore.GetDBInstance()
	dir := t.TempDir()
	fakeDB := filepath.Join(dir, "wait.db")
	fakeWAL := fakeDB + "-wal"

	// No -wal or small -wal => PASSIVE.
	if err := os.WriteFile(fakeWAL, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode := checkpointWALRoutine(db, fakeDB); mode != "PASSIVE" {
		t.Fatalf("expected PASSIVE checkpoint for small WAL, got %q", mode)
	}

	// Oversized -wal => TRUNCATE escalation.
	if err := os.WriteFile(fakeWAL, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode := checkpointWALRoutine(db, fakeDB); mode != "TRUNCATE" {
		t.Fatalf("expected TRUNCATE checkpoint for oversized WAL, got %q", mode)
	}

	// Explicit shutdown CheckpointWALTruncate succeeds cleanly.
	if err := CheckpointWALTruncate(); err != nil {
		t.Fatalf("CheckpointWALTruncate: %v", err)
	}
}
