package records

import (
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// Missing / invalid host-temperature samples must not participate in compaction
// percentiles as if they were 0°C. review-2026-09-23 T3A
func TestRecordGroupDataHostTempSkipsInvalid(t *testing.T) {
	var g recordGroupData
	g.Add(models.Record{Temp: 0, TempStatus: "missing"})
	g.Add(models.Record{Temp: 0, TempStatus: "unsupported"})
	g.Add(models.Record{Temp: 0, TempStatus: ""}) // legacy row
	g.Add(models.Record{Temp: 0, TempStatus: "error"})
	if len(g.Temp) != 0 {
		t.Fatalf("invalid samples must not enter the temp group: %v", g.Temp)
	}
	rec := g.Build("u", time.Unix(0, 0).UTC())
	if rec.TempStatus != "missing" {
		t.Fatalf("status=%s want missing", rec.TempStatus)
	}
	if rec.Temp != 0 {
		t.Fatalf("temp must stay 0 when missing, got %v", rec.Temp)
	}

	g = recordGroupData{}
	g.Add(models.Record{Temp: 0, TempStatus: "ok"})
	g.Add(models.Record{Temp: 40, TempStatus: "ok"})
	g.Add(models.Record{Temp: 50, TempStatus: "ok"})
	g.Add(models.Record{Temp: 0, TempStatus: "missing"})
	rec = g.Build("u", time.Unix(0, 0).UTC())
	if rec.TempStatus != "ok" {
		t.Fatalf("status=%s", rec.TempStatus)
	}
	// P70 of {0,40,50} with linear interpolation is 44 (valid 0°C is a real sample).
	if rec.Temp < 43.9 || rec.Temp > 44.1 {
		t.Fatalf("temp=%v want ~44", rec.Temp)
	}
}

// Unit test for percentile helper used by host-temp compaction.
func TestGetFloat32PercentileEmpty(t *testing.T) {
	if getFloat32Percentile(nil, 0.7) != 0 {
		t.Fatal("empty input")
	}
}
