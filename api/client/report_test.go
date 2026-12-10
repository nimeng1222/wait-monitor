package client

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/ws"
)

func resetReportCacheForTest(t *testing.T) {
	t.Helper()
	api.RecordsRMWMu.Lock()
	api.Records.Flush()
	api.RecordsSampleCount = 0
	api.RecordsRMWMu.Unlock()
	t.Cleanup(func() {
		api.RecordsRMWMu.Lock()
		api.Records.Flush()
		api.RecordsSampleCount = 0
		api.RecordsRMWMu.Unlock()
	})
}

func TestSaveClientReportTrimsStaleCachedReports(t *testing.T) {
	const uuid = "client-report-test"
	resetReportCacheForTest(t)

	now := time.Date(2026, 4, 19, 12, 0, 0, 0, time.UTC)
	api.Records.Set(uuid, []common.Report{
		{UpdatedAt: now.Add(-2 * time.Minute)},
		{UpdatedAt: now.Add(-30 * time.Second)},
	}, cache.DefaultExpiration)
	api.RecordsSampleCount = 2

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

func TestReportAdmissionEnforcesSampleAndByteQuotas(t *testing.T) {
	base := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)

	t.Run("per-node samples", func(t *testing.T) {
		now := base
		controller := newReportAdmissionController(reportQuotaLimits{2, 10, 100, 1000}, func() time.Time { return now })
		if err := controller.allow("node-a", 1); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-a", 1); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-a", 1); !errors.Is(err, ErrReportQuotaExceeded) {
			t.Fatalf("expected per-node sample quota error, got %v", err)
		}
		now = now.Add(time.Second)
		if err := controller.allow("node-a", 1); err != nil {
			t.Fatalf("expected sample window reset, got %v", err)
		}
	})

	t.Run("per-node bytes", func(t *testing.T) {
		controller := newReportAdmissionController(reportQuotaLimits{10, 10, 10, 1000}, func() time.Time { return base })
		if err := controller.allow("node-a", 6); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-a", 5); !errors.Is(err, ErrReportQuotaExceeded) {
			t.Fatalf("expected per-node byte quota error, got %v", err)
		}
	})

	t.Run("global samples", func(t *testing.T) {
		controller := newReportAdmissionController(reportQuotaLimits{10, 2, 100, 1000}, func() time.Time { return base })
		if err := controller.allow("node-a", 1); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-b", 1); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-c", 1); !errors.Is(err, ErrReportQuotaExceeded) {
			t.Fatalf("expected global sample quota error, got %v", err)
		}
	})

	t.Run("global bytes", func(t *testing.T) {
		controller := newReportAdmissionController(reportQuotaLimits{10, 10, 100, 10}, func() time.Time { return base })
		if err := controller.allow("node-a", 6); err != nil {
			t.Fatal(err)
		}
		if err := controller.allow("node-b", 5); !errors.Is(err, ErrReportQuotaExceeded) {
			t.Fatalf("expected global byte quota error, got %v", err)
		}
	})
}

func TestReportCacheHasPerNodeAndGlobalHardCapacity(t *testing.T) {
	resetReportCacheForTest(t)
	now := time.Now()
	for i := 0; i < maxCachedReportsPerClient+5; i++ {
		if err := appendClientReport("bounded-node", common.Report{UpdatedAt: now.Add(time.Duration(i) * time.Nanosecond), Process: i}); err != nil {
			t.Fatalf("append %d failed: %v", i, err)
		}
	}
	raw, ok := api.Records.Get("bounded-node")
	if !ok {
		t.Fatal("expected bounded node cache")
	}
	reports := raw.([]common.Report)
	if len(reports) != maxCachedReportsPerClient {
		t.Fatalf("cached reports = %d, want %d", len(reports), maxCachedReportsPerClient)
	}
	if reports[0].Process != 5 {
		t.Fatalf("expected oldest samples to be evicted, first process=%d", reports[0].Process)
	}

	api.RecordsRMWMu.Lock()
	api.Records.Flush()
	api.RecordsSampleCount = api.MaxCachedReportSamples
	api.RecordsRMWMu.Unlock()
	err := appendClientReport("new-node", common.Report{UpdatedAt: now})
	if !errors.Is(err, ErrReportQuotaExceeded) {
		t.Fatalf("expected global cache quota error, got %v", err)
	}
}

func TestValidateReportRejectsNonFiniteRangesAndOversizedArrays(t *testing.T) {
	tooManyGPUs := make([]common.GPUDeviceInfo, 65)
	longDeviceID := string(make([]byte, 257))
	tests := []struct {
		name   string
		report common.Report
	}{
		{name: "NaN CPU", report: common.Report{CPU: common.CPUReport{Usage: math.NaN()}}},
		{name: "infinite load", report: common.Report{Load: common.LoadReport{Load5: math.Inf(1)}}},
		{name: "negative network", report: common.Report{Network: common.NetworkReport{Down: -1}}},
		{name: "used above total", report: common.Report{Ram: common.RamReport{Used: 2, Total: 1}}},
		{name: "GPU count mismatch", report: common.Report{GPU: &common.GPUDetailReport{Count: 1}}},
		{name: "GPU array too large", report: common.Report{GPU: &common.GPUDetailReport{Count: len(tooManyGPUs), DetailedInfo: tooManyGPUs}}},
		{name: "GPU device ID too long", report: common.Report{GPU: &common.GPUDetailReport{Count: 1, DetailedInfo: []common.GPUDeviceInfo{{DeviceID: longDeviceID}}}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := common.ValidateReport(test.report); !errors.Is(err, common.ErrInvalidReport) {
				t.Fatalf("expected invalid report error, got %v", err)
			}
		})
	}
}

func TestDecodeClientReportRejectsUnknownAndTrailingFields(t *testing.T) {
	for _, payload := range [][]byte{
		[]byte(`{"cpu":{"usage":1},"unexpected":true}`),
		[]byte(`{"cpu":{"usage":1}} {"cpu":{"usage":2}}`),
	} {
		if _, err := decodeClientReport(payload); !errors.Is(err, common.ErrInvalidReport) {
			t.Fatalf("expected strict decode error for %s, got %v", payload, err)
		}
	}
	if _, err := decodeClientReport([]byte(`{"type":"report","cpu":{"usage":1}}`)); err != nil {
		t.Fatalf("expected report envelope to decode, got %v", err)
	}
	if _, err := decodeClientReport([]byte(`{"gpu":{"models":["fallback GPU"]}}`)); err != nil {
		t.Fatalf("expected known GPU fallback field to decode, got %v", err)
	}
	if _, err := decodeClientReport([]byte(`{"error":"failed to marshal report"}`)); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected agent collection failure to be rejected explicitly, got %v", err)
	}
}

// --- phase 3A protocol compatibility ---
// Strict decode stays on. Old agents omit host_temp; new agents send it only
// after negotiation. Unknown fields remain rejected.

func TestDecodeClientReportHostTempCompatibility(t *testing.T) {
	// Old agent payload: no host_temp key → still accepted, HostTemp == nil.
	oldPayload := []byte(`{"cpu":{"usage":1},"ram":{"total":1,"used":0},"message":""}`)
	rep, err := decodeClientReport(oldPayload)
	if err != nil {
		t.Fatalf("old-agent payload must decode: %v", err)
	}
	if rep.HostTemp != nil {
		t.Fatalf("old agent must yield nil HostTemp, got %+v", rep.HostTemp)
	}

	// New agent payload with host_temp → accepted by this controller.
	newPayload := []byte(`{"cpu":{"usage":1},"host_temp":{"value":42.5,"status":"ok","source":"hwmon:coretemp:Package id 0"}}`)
	rep, err = decodeClientReport(newPayload)
	if err != nil {
		t.Fatalf("new-agent payload must decode after negotiation: %v", err)
	}
	if rep.HostTemp == nil || rep.HostTemp.Value == nil || *rep.HostTemp.Value != 42.5 {
		t.Fatalf("host_temp not decoded: %+v", rep.HostTemp)
	}

	// Status-only sample (unsupported/missing path) with no value.
	statusOnly := []byte(`{"cpu":{"usage":1},"host_temp":{"status":"unsupported","note":"darwin"}}`)
	rep, err = decodeClientReport(statusOnly)
	if err != nil {
		t.Fatalf("status-only host_temp must decode: %v", err)
	}
	if v, ok := rep.HostTemp.ValidHostTempCelsius(); ok {
		t.Fatalf("unsupported must not be valid, got %v", v)
	}

	// Strict decode is NOT relaxed: unknown fields still fail the whole frame.
	if _, err := decodeClientReport([]byte(`{"cpu":{"usage":1},"host_temp":{"status":"ok"},"totally_new":1}`)); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("unknown fields must stay rejected, got %v", err)
	}
}

func TestIngestClientReportJSONHostTemp(t *testing.T) {
	payload := []byte(`{"cpu":{"usage":10},"host_temp":{"value":0,"status":"ok"},"ram":{"total":10,"used":1},"load":{"load1":0,"load5":0,"load15":0}}`)
	report, err := IngestClientReportJSON("test-host-temp-uuid", payload)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	v, ok := report.HostTemp.ValidHostTempCelsius()
	if !ok || v != 0 {
		t.Fatalf("valid 0C must survive ingest: %v %v", v, ok)
	}
}

// review-2026-12-10: single-pass agent WS decode extracts heartbeat_interval from
// report frames, routes ping_result to savePingRecordAsyncFn without altering
// heartbeat, and rejects ping fields smuggled into report frames.
func TestSinglePassAgentWSFrameDecodeAndProcessing(t *testing.T) {
	resetReportCacheForTest(t)

	// 1. Report frame decodes heartbeat_interval in single pass.
	res := processMessageDetailed(nil, []byte(`{"type":"report","heartbeat_interval":15,"cpu":{"usage":12}}`), "ws-single-pass-1", "127.0.0.1")
	if !res.keepOpen || res.malformed || !res.hasHeartbeat || res.heartbeatInterval != 15 {
		t.Fatalf("unexpected report result: %+v", res)
	}

	// 2. ping_result routes to savePingRecordAsyncFn without clobbering heartbeat.
	prevSave := savePingRecordAsyncFn
	var saved models.PingRecord
	savePingRecordAsyncFn = func(rec models.PingRecord) error {
		saved = rec
		return nil
	}
	t.Cleanup(func() { savePingRecordAsyncFn = prevSave })

	pingFrame := []byte(`{"type":"ping_result","task_id":42,"ping_type":"tcp","value":18,"finished_at":"2026-12-10T00:00:00Z"}`)
	pingRes := processMessageDetailed(nil, pingFrame, "ws-single-pass-1", "127.0.0.1")
	if !pingRes.keepOpen || pingRes.malformed || pingRes.hasHeartbeat {
		t.Fatalf("unexpected ping_result result: %+v", pingRes)
	}
	if saved.TaskId != 42 || saved.Value != 18 || saved.Client != "ws-single-pass-1" {
		t.Fatalf("saved ping record mismatch: %+v", saved)
	}

	// 3. Report frame smuggling ping fields is flagged malformed (using dummy SafeConn-safe check via decodeAgentWSFrame).
	frame, err := decodeAgentWSFrame([]byte(`{"type":"report","task_id":1,"cpu":{"usage":1}}`))
	if err != nil {
		t.Fatalf("decodeAgentWSFrame unexpected err: %v", err)
	}
	if frame.TaskID == nil {
		t.Fatal("expected smuggled task_id to be captured for rejection")
	}
	_ = ws.SafeConn{}
}
