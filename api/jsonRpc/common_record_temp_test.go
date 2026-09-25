package jsonRpc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wait/wait/database/models"
)

func TestFilterRecordsByLoadTypeTempOmitsMissing(t *testing.T) {
	recs := []models.Record{
		{Client: "u", Temp: 0, TempStatus: "ok"},
		{Client: "u", Temp: 0, TempStatus: "missing"},
		{Client: "u", Temp: 0, TempStatus: "unsupported"},
		{Client: "u", Temp: 0, TempStatus: "error"},
		{Client: "u", Temp: 55, TempStatus: "ok"},
	}
	out := filterRecordsByLoadType(recs, "temp")
	if len(out) != 5 {
		t.Fatalf("len=%d", len(out))
	}
	// Only ok rows carry a temp pointer; valid 0°C is kept.
	var withTemp int
	for _, rec := range out {
		if rec.Temp != nil {
			withTemp++
		}
	}
	if withTemp != 2 {
		t.Fatalf("expected 2 temp points (including valid 0C), got %d", withTemp)
	}
	if out[0].Temp == nil || *out[0].Temp != 0 {
		t.Fatalf("valid 0C must be present: %+v", out[0])
	}
	if out[1].Temp != nil || out[2].Temp != nil || out[3].Temp != nil {
		t.Fatal("missing/unsupported/error rows must omit temp")
	}
	if out[4].Temp == nil || *out[4].Temp != 55 {
		t.Fatalf("ok sample: %+v", out[4])
	}
}

func TestRecordLikeHostTempPointer(t *testing.T) {
	// hostTempPtr is package-private in common.go; re-check via filter path above.
	// Keep a local sanity on models defaults.
	rec := models.Record{}
	if rec.TempStatus != "" {
		t.Fatalf("legacy default status should be empty, got %q", rec.TempStatus)
	}
}

// TestFilterRecordsByLoadTypeTempEmitsTempStatus 锁定设计 §6：load_type=temp 扁平
// 投影在 ok 点输出 temp 的同时必须一并输出 temp_status:"ok"；非 ok 点保持不输出
// temp/temp_status；其它 load_type 的既有投影字段不回归。review-2026-09-23 T3A
func TestFilterRecordsByLoadTypeTempEmitsTempStatus(t *testing.T) {
	recs := []models.Record{
		{Client: "u", Temp: 42.5, TempStatus: "ok"},
		{Client: "u", Temp: 0, TempStatus: "missing"},
		{Client: "u", Temp: 7.25, TempStatus: "ok"},
	}
	out := filterRecordsByLoadType(recs, "temp")
	if len(out) != 3 {
		t.Fatalf("len=%d", len(out))
	}

	okJSON, err := json.Marshal(out[0])
	if err != nil {
		t.Fatalf("marshal ok point: %v", err)
	}
	var okFields map[string]any
	if err := json.Unmarshal(okJSON, &okFields); err != nil {
		t.Fatalf("unmarshal ok point: %v", err)
	}
	if got, ok := okFields["temp_status"].(string); !ok || got != "ok" {
		t.Fatalf("ok point must carry temp_status \"ok\", got %s", okJSON)
	}
	if got, ok := okFields["temp"].(float64); !ok || got != 42.5 {
		t.Fatalf("temp value must not change, got %s", okJSON)
	}
	if !strings.Contains(string(okJSON), `"client":"u"`) {
		t.Fatalf("existing projection fields regressed: %s", okJSON)
	}

	missJSON, err := json.Marshal(out[1])
	if err != nil {
		t.Fatalf("marshal missing point: %v", err)
	}
	if strings.Contains(string(missJSON), "temp") {
		t.Fatalf("non-ok point must omit temp and temp_status: %s", missJSON)
	}

	secondJSON, err := json.Marshal(out[2])
	if err != nil {
		t.Fatalf("marshal second ok point: %v", err)
	}
	if !strings.Contains(string(secondJSON), `"temp_status":"ok"`) || !strings.Contains(string(secondJSON), `"temp":7.25`) {
		t.Fatalf("second ok point: %s", secondJSON)
	}

	// 其它 load_type 不得混入 temp_status。
	cpuOut := filterRecordsByLoadType([]models.Record{{Client: "u", Cpu: 3, TempStatus: "ok"}}, "cpu")
	cpuJSON, err := json.Marshal(cpuOut[0])
	if err != nil {
		t.Fatalf("marshal cpu point: %v", err)
	}
	if strings.Contains(string(cpuJSON), "temp_status") {
		t.Fatalf("cpu projection must not emit temp_status: %s", cpuJSON)
	}
	if !strings.Contains(string(cpuJSON), `"cpu":3`) {
		t.Fatalf("cpu projection fields regressed: %s", cpuJSON)
	}
}
