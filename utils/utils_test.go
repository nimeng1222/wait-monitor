package utils

import (
	"testing"
	"time"

	"github.com/wait/wait/common"
)

func TestAverageReportDoesNotMutateInputOrder(t *testing.T) {
	records := []common.Report{
		{CPU: common.CPUReport{Usage: 10}, Ram: common.RamReport{Used: 1, Total: 8}, Swap: common.RamReport{Used: 1, Total: 8}, Disk: common.DiskReport{Used: 1, Total: 8}, Load: common.LoadReport{Load1: 1}, Network: common.NetworkReport{Down: 1, Up: 1, TotalUp: 1, TotalDown: 1}, Process: 1, Connections: common.ConnectionsReport{TCP: 1, UDP: 1}},
		{CPU: common.CPUReport{Usage: 80}, Ram: common.RamReport{Used: 2, Total: 8}, Swap: common.RamReport{Used: 2, Total: 8}, Disk: common.DiskReport{Used: 2, Total: 8}, Load: common.LoadReport{Load1: 2}, Network: common.NetworkReport{Down: 2, Up: 2, TotalUp: 2, TotalDown: 2}, Process: 2, Connections: common.ConnectionsReport{TCP: 2, UDP: 2}},
		{CPU: common.CPUReport{Usage: 50}, Ram: common.RamReport{Used: 3, Total: 8}, Swap: common.RamReport{Used: 3, Total: 8}, Disk: common.DiskReport{Used: 3, Total: 8}, Load: common.LoadReport{Load1: 3}, Network: common.NetworkReport{Down: 3, Up: 3, TotalUp: 3, TotalDown: 3}, Process: 3, Connections: common.ConnectionsReport{TCP: 3, UDP: 3}},
	}
	originalCPUOrder := []float64{records[0].CPU.Usage, records[1].CPU.Usage, records[2].CPU.Usage}

	_ = AverageReport("u", time.Now(), records, 0.5)

	for i, expected := range originalCPUOrder {
		if records[i].CPU.Usage != expected {
			t.Fatalf("expected records[%d].CPU.Usage=%v, got %v", i, expected, records[i].CPU.Usage)
		}
	}
}

func TestAverageGPUReportsUsesStableDeviceIDAcrossArrayReordering(t *testing.T) {
	reports := []common.Report{
		{GPU: &common.GPUDetailReport{Count: 2, DetailedInfo: []common.GPUDeviceInfo{
			{DeviceID: "amd:uid:a", Name: "GPU A", Utilization: 10},
			{DeviceID: "nvidia:uuid:b", Name: "GPU B", Utilization: 20},
		}}},
		{GPU: &common.GPUDetailReport{Count: 2, DetailedInfo: []common.GPUDeviceInfo{
			{DeviceID: "nvidia:uuid:b", Name: "GPU B", Utilization: 40},
			{DeviceID: "amd:uid:a", Name: "GPU A", Utilization: 30},
		}}},
	}

	got := AverageGPUReports("node", time.Now(), reports, 0)
	if len(got) != 2 {
		t.Fatalf("GPU records = %d, want 2", len(got))
	}
	if got[0].DeviceID != "amd:uid:a" || got[0].Utilization != 20 {
		t.Fatalf("GPU A aggregation = %#v", got[0])
	}
	if got[1].DeviceID != "nvidia:uuid:b" || got[1].Utilization != 30 {
		t.Fatalf("GPU B aggregation = %#v", got[1])
	}
}

func TestAverageGPUReportsKeepsLegacyIndexFallback(t *testing.T) {
	reports := []common.Report{{GPU: &common.GPUDetailReport{Count: 2, DetailedInfo: []common.GPUDeviceInfo{
		{Name: "legacy A", Utilization: 10},
		{Name: "legacy B", Utilization: 20},
	}}}}
	got := AverageGPUReports("node", time.Now(), reports, 0)
	if len(got) != 2 || got[0].DeviceIndex != 0 || got[1].DeviceIndex != 1 {
		t.Fatalf("legacy GPU aggregation = %#v", got)
	}
}
