package utils

import (
	"testing"
	"time"

	"github.com/wait/wait/common"
)

func floatPtr(v float64) *float64 { return &v }

func TestAverageReportHostTempValid(t *testing.T) {
	recs := []common.Report{
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusOK, Value: floatPtr(40)}},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusOK, Value: floatPtr(50)}},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusOK, Value: floatPtr(0)}}, // valid 0°C
	}
	got := AverageReport("u", time.Now(), recs, 0)
	if got.TempStatus != common.HostTempStatusOK {
		t.Fatalf("status=%s", got.TempStatus)
	}
	// mean of 40,50,0 = 30
	if got.Temp < 29.9 || got.Temp > 30.1 {
		t.Fatalf("temp=%v want ~30", got.Temp)
	}
}

func TestAverageReportHostTempSkipsMissing(t *testing.T) {
	recs := []common.Report{
		{HostTemp: nil},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusError}},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusOK, Value: floatPtr(44)}},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusOK, Value: floatPtr(46)}},
	}
	got := AverageReport("u", time.Now(), recs, 0.5)
	if got.TempStatus != common.HostTempStatusOK {
		t.Fatalf("status=%s", got.TempStatus)
	}
	if got.Temp < 43.9 || got.Temp > 46.1 {
		t.Fatalf("temp=%v must ignore missing samples (want ~45)", got.Temp)
	}
}

func TestAverageReportHostTempAllMissing(t *testing.T) {
	recs := []common.Report{
		{HostTemp: nil},
		{HostTemp: &common.HostTempReport{Status: common.HostTempStatusUnsupported, Note: "darwin"}},
	}
	got := AverageReport("u", time.Now(), recs, 0)
	if got.TempStatus != common.HostTempStatusUnsupported {
		t.Fatalf("status=%s want unsupported", got.TempStatus)
	}
	if got.Temp != 0 {
		t.Fatalf("temp must stay 0 when missing, got %v", got.Temp)
	}
}

func TestAverageReportHostTempNoField(t *testing.T) {
	got := AverageReport("u", time.Now(), []common.Report{{}}, 0)
	if got.TempStatus != common.HostTempStatusMissing {
		t.Fatalf("status=%s", got.TempStatus)
	}
}
