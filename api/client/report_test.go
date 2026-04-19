package client

import (
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
)

func TestSaveClientReportTrimsStaleCachedReports(t *testing.T) {
	const uuid = "client-report-test"
	defer api.Records.Delete(uuid)

	now := time.Date(2026, 4, 19, 12, 0, 0, 0, time.UTC)
	api.Records.Set(uuid, []common.Report{
		{UpdatedAt: now.Add(-2 * time.Minute)},
		{UpdatedAt: now.Add(-30 * time.Second)},
	}, cache.DefaultExpiration)

	err := SaveClientReport(uuid, common.Report{
		UpdatedAt: now,
		CPU:       common.CPUReport{Usage: 0},
	})
	if err != nil {
		t.Fatalf("failed to save report: %v", err)
	}

	raw, ok := api.Records.Get(uuid)
	if !ok {
		t.Fatal("expected trimmed reports to remain in cache")
	}
	reports, ok := raw.([]common.Report)
	if !ok {
		t.Fatalf("expected cached reports slice, got %T", raw)
	}
	if len(reports) != 2 {
		t.Fatalf("expected stale report to be trimmed, got %d reports", len(reports))
	}
	if !reports[0].UpdatedAt.Equal(now.Add(-30 * time.Second)) {
		t.Fatalf("expected recent cached report to be preserved, got %#v", reports)
	}
	if reports[1].CPU.Usage != 0.01 {
		t.Fatalf("expected zero cpu usage to be normalized, got %#v", reports[1])
	}
}
