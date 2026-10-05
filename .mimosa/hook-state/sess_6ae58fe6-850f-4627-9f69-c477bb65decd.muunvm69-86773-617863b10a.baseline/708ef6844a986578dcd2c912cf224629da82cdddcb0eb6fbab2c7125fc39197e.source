package common

import (
	"errors"
	"fmt"
	"math"
)

var ErrInvalidReport = errors.New("invalid client report")

const (
	maxReportGPUDevices   = 64
	maxReportDeviceID     = 256
	maxReportDeviceName   = 256
	maxReportMessageBytes = 16 << 10
	maxReportCount        = 10_000_000
)

// ValidateReport applies the same structural and numeric checks to every
// report transport. Keep this independent of HTTP, WebSocket, and gRPC so a
// compatibility entry point cannot bypass validation. review-2026-08-16 P1-9
func ValidateReport(report Report) error {
	invalid := func(format string, args ...interface{}) error {
		return fmt.Errorf("%w: %s", ErrInvalidReport, fmt.Sprintf(format, args...))
	}
	finiteRange := func(name string, value, minValue, maxValue float64) error {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return invalid("%s must be finite", name)
		}
		if value < minValue || value > maxValue {
			return invalid("%s must be between %g and %g", name, minValue, maxValue)
		}
		return nil
	}
	nonNegative := func(name string, value int64) error {
		if value < 0 {
			return invalid("%s must be non-negative", name)
		}
		return nil
	}
	usedWithinTotal := func(name string, used, total int64) error {
		if err := nonNegative(name+".used", used); err != nil {
			return err
		}
		if err := nonNegative(name+".total", total); err != nil {
			return err
		}
		// Some compatibility agents send state before their static totals have
		// arrived. A zero total therefore means unknown, not an actual limit.
		if total > 0 && used > total {
			return invalid("%s.used must not exceed %s.total", name, name)
		}
		return nil
	}

	if len(report.UUID) > 128 {
		return invalid("uuid is too long")
	}
	if len(report.CPU.Name) > maxReportDeviceName || len(report.CPU.Arch) > 64 {
		return invalid("CPU metadata is too long")
	}
	if report.CPU.Cores < 0 || report.CPU.Cores > 4096 {
		return invalid("CPU.cores is outside the supported range")
	}
	if err := finiteRange("CPU.usage", report.CPU.Usage, 0, 100); err != nil {
		return err
	}
	for name, value := range map[string]float64{
		"load.load1":  report.Load.Load1,
		"load.load5":  report.Load.Load5,
		"load.load15": report.Load.Load15,
	} {
		if err := finiteRange(name, value, 0, 1000); err != nil {
			return err
		}
	}
	if err := finiteRange("heartbeat_interval", report.HeartbeatInterval, 0, 3600); err != nil {
		return err
	}
	if err := usedWithinTotal("ram", report.Ram.Used, report.Ram.Total); err != nil {
		return err
	}
	if err := usedWithinTotal("swap", report.Swap.Used, report.Swap.Total); err != nil {
		return err
	}
	if err := usedWithinTotal("disk", report.Disk.Used, report.Disk.Total); err != nil {
		return err
	}
	for name, value := range map[string]int64{
		"network.up":         report.Network.Up,
		"network.down":       report.Network.Down,
		"network.total_up":   report.Network.TotalUp,
		"network.total_down": report.Network.TotalDown,
		"uptime":             report.Uptime,
	} {
		if err := nonNegative(name, value); err != nil {
			return err
		}
	}
	for name, value := range map[string]int{
		"process":         report.Process,
		"connections.tcp": report.Connections.TCP,
		"connections.udp": report.Connections.UDP,
	} {
		if value < 0 || value > maxReportCount {
			return invalid("%s is outside the supported range", name)
		}
	}
	// network.bootId 可选（老 agent 不带）；出现时必须是安全字符集内的短标识，
	// 避免任意字节进入 traffic_states 存储。review-2026-10-05
	if err := validateBootID(report.Network.BootID); err != nil {
		return err
	}
	if len(report.Message) > maxReportMessageBytes || len(report.Method) > 64 {
		return invalid("report text field is too long")
	}

	// Host temperature is independent of GPU and must be validated even when
	// GPU is absent. review-2026-09-23 T3A
	if report.HostTemp != nil {
		ht := report.HostTemp
		switch ht.Status {
		case HostTempStatusOK:
			if ht.Value == nil {
				return invalid("host_temp.value is required when status is ok")
			}
			if err := finiteRange("host_temp.value", *ht.Value, -50, 150); err != nil {
				return err
			}
		case HostTempStatusUnsupported, HostTempStatusUnavailable, HostTempStatusError:
			// Non-ok samples must not carry a value — missing must never look
			// like a real 0°C reading to downstream aggregators.
			if ht.Value != nil {
				return invalid("host_temp.value must be absent when status is %s", ht.Status)
			}
		default:
			return invalid("host_temp.status is not recognized")
		}
		if len(ht.Source) > maxReportDeviceID || len(ht.Note) > 256 {
			return invalid("host_temp metadata is too long")
		}
	}

	if report.GPU == nil {
		return nil
	}
	if report.GPU.Count < 0 || report.GPU.Count > maxReportGPUDevices {
		return invalid("gpu.count is outside the supported range")
	}
	if len(report.GPU.DetailedInfo) > maxReportGPUDevices {
		return invalid("gpu.detailed_info has too many entries")
	}
	if len(report.GPU.Models) > maxReportGPUDevices {
		return invalid("gpu.models has too many entries")
	}
	for i, model := range report.GPU.Models {
		if len(model) > maxReportDeviceName {
			return invalid("gpu.models[%d] is too long", i)
		}
	}
	if report.GPU.Count != len(report.GPU.DetailedInfo) {
		return invalid("gpu.count does not match gpu.detailed_info")
	}
	if err := finiteRange("gpu.average_usage", report.GPU.AverageUsage, 0, 100); err != nil {
		return err
	}
	for i, device := range report.GPU.DetailedInfo {
		prefix := fmt.Sprintf("gpu.detailed_info[%d]", i)
		if len(device.DeviceID) > maxReportDeviceID {
			return invalid("%s.device_id is too long", prefix)
		}
		if len(device.Name) > maxReportDeviceName {
			return invalid("%s.name is too long", prefix)
		}
		if err := usedWithinTotal(prefix+".memory", device.MemoryUsed, device.MemoryTotal); err != nil {
			return err
		}
		if err := finiteRange(prefix+".utilization", device.Utilization, 0, 100); err != nil {
			return err
		}
		if device.Temperature < -273 || device.Temperature > 2000 {
			return invalid("%s.temperature is outside the supported range", prefix)
		}
	}
	return nil
}

// validateBootID 校验可选的 network.bootId：空表示老 agent（走兼容路径）；
// 非空时限制长度与字符集（字母/数字/连字符），与 agent 侧 "boot-<unix秒>"
// 及 /proc boot_id（UUID 形态）兼容，同时阻断任意字节入库。review-2026-10-05
func validateBootID(bootID string) error {
	invalidBootID := func(format string, args ...interface{}) error {
		return fmt.Errorf("%w: %s", ErrInvalidReport, fmt.Sprintf(format, args...))
	}
	if bootID == "" {
		return nil
	}
	if len(bootID) > 64 {
		return invalidBootID("network.boot_id is too long")
	}
	for _, r := range bootID {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r == '-':
		default:
			return invalidBootID("network.boot_id contains unsupported characters")
		}
	}
	return nil
}
