package common

import "time"

type Message struct {
	Type      string `json:"type"`
	Content   string `json:"content"`
	Sender    string `json:"sender"`
	Timestamp int64  `json:"timestamp"`
}

type ClientConfig struct {
	ClientUUID  string    `json:"client_uuid" gorm:"type:uuid;primaryKey;foreignKey:ClientUUID;references:UUID;constraint:OnDelete:CASCADE"`
	CPU         bool      `json:"cpu" gorm:"default:true"`
	GPU         bool      `json:"gpu" gorm:"default:true"`
	RAM         bool      `json:"ram" gorm:"default:true"`
	SWAP        bool      `json:"swap" gorm:"default:true"`
	LOAD        bool      `json:"load" gorm:"default:true"`
	UPTIME      bool      `json:"uptime" gorm:"default:true"`
	TEMP        bool      `json:"temp" gorm:"default:true"`
	OS          bool      `json:"os" gorm:"default:true"`
	DISK        bool      `json:"disk" gorm:"default:true"`
	NET         bool      `json:"net" gorm:"default:true"`
	PROCESS     bool      `json:"process" gorm:"default:true"`
	Connections bool      `json:"connections" gorm:"default:true"`
	Interval    int       `json:"interval" gorm:"default:3;check:Interval >= 1"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ClientInfo stores static client information
// Deprecated: Use models.Client instead.
type ClientInfo struct {
	UUID           string    `json:"uuid,omitempty" gorm:"type:varchar(36);primaryKey;foreignKey:ClientUUID;references:UUID;constraint:OnDelete:CASCADE"`
	Name           string    `json:"name" gorm:"type:varchar(100);not null"`
	CpuName        string    `json:"cpu_name" gorm:"type:varchar(100)"`
	Virtualization string    `json:"virtualization" gorm:"type:varchar(50)"`
	Arch           string    `json:"arch" gorm:"type:varchar(50)"`
	CpuCores       int       `json:"cpu_cores" gorm:"type:int"`
	OS             string    `json:"os" gorm:"type:varchar(100)"`
	GpuName        string    `json:"gpu_name" gorm:"type:varchar(100)"`
	IPv4           string    `json:"ipv4,omitempty" gorm:"type:varchar(100)"`
	IPv6           string    `json:"ipv6,omitempty" gorm:"type:varchar(100)"`
	Region         string    `json:"region" gorm:"type:varchar(100)"`
	Remark         string    `json:"remark,omitempty" gorm:"type:longtext"`
	PublicRemark   string    `json:"public_remark,omitempty" gorm:"type:longtext"`
	MemTotal       int64     `json:"mem_total" gorm:"type:bigint"`
	SwapTotal      int64     `json:"swap_total" gorm:"type:bigint"`
	DiskTotal      int64     `json:"disk_total" gorm:"type:bigint"`
	Version        string    `json:"version,omitempty" gorm:"type:varchar(100)"`
	Weight         int       `json:"weight" gorm:"type:int"`
	Price          float64   `json:"price"`
	BillingCycle   int       `json:"billing_cycle"`
	ExpiredAt      time.Time `json:"expired_at" gorm:"type:timestamp"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type IPAddress struct {
	Ipv4 string `json:"ipv4"`
	Ipv6 string `json:"ipv6"`
}
type Report struct {
	UUID              string            `json:"uuid,omitempty"`
	CPU               CPUReport         `json:"cpu"`
	Ram               RamReport         `json:"ram"`
	Swap              RamReport         `json:"swap"`
	Load              LoadReport        `json:"load"`
	Disk              DiskReport        `json:"disk"`
	Network           NetworkReport     `json:"network"`
	Connections       ConnectionsReport `json:"connections"`
	GPU               *GPUDetailReport  `json:"gpu,omitempty"`       // 新增GPU详细信息
	HostTemp          *HostTempReport   `json:"host_temp,omitempty"` // 主机温度；nil=旧 agent 或未协商启用
	Uptime            int64             `json:"uptime"`
	Process           int               `json:"process"`
	Message           string            `json:"message"`
	Method            string            `json:"method,omitempty"`
	HeartbeatInterval float64           `json:"heartbeat_interval,omitempty"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

// Host temperature status values. Distinguish a valid 0°C sample from
// missing / unsupported / failed collection. review-2026-09-23 T3A
const (
	HostTempStatusOK          = "ok"
	HostTempStatusUnsupported = "unsupported"
	HostTempStatusUnavailable = "unavailable"
	HostTempStatusError       = "error"
	// HostTempStatusMissing is used for stored rows / live views when the agent
	// did not send host_temp (old agent or reporting disabled).
	HostTempStatusMissing = "missing"
)

// HostTempReport is the host (not GPU) temperature sample.
type HostTempReport struct {
	// Value is degrees Celsius. Present only when Status == ok (and 0°C is valid).
	Value  *float64 `json:"value,omitempty"`
	Status string   `json:"status"`
	Source string   `json:"source,omitempty"` // sensor id for diagnostics
	Note   string   `json:"note,omitempty"`   // e.g. Windows thermal-zone caveat
}

// ValidHostTempCelsius returns the sample only when it is a real reading.
func (h *HostTempReport) ValidHostTempCelsius() (float64, bool) {
	if h == nil || h.Status != HostTempStatusOK || h.Value == nil {
		return 0, false
	}
	return *h.Value, true
}

// HostTempStatusOrMissing normalizes an optional report into a storage status.
func HostTempStatusOrMissing(h *HostTempReport) string {
	if h == nil {
		return HostTempStatusMissing
	}
	switch h.Status {
	case HostTempStatusOK, HostTempStatusUnsupported, HostTempStatusUnavailable, HostTempStatusError:
		return h.Status
	default:
		return HostTempStatusError
	}
}

type CPUReport struct {
	Name  string  `json:"name,omitempty"`
	Cores int     `json:"cores,omitempty"`
	Arch  string  `json:"arch,omitempty"`
	Usage float64 `json:"usage,omitempty"`
}

// GPUDetailReport 详细GPU信息报告
type GPUDetailReport struct {
	Count        int             `json:"count"`            // GPU数量
	AverageUsage float64         `json:"average_usage"`    // 平均使用率
	DetailedInfo []GPUDeviceInfo `json:"detailed_info"`    // 每个GPU的详细信息
	Models       []string        `json:"models,omitempty"` // 详细采集失败时的兼容降级字段
}

// GPUDeviceInfo 单个GPU设备信息
type GPUDeviceInfo struct {
	DeviceID    string  `json:"device_id,omitempty"` // Agent 提供的稳定设备标识；旧 Agent 可为空
	Name        string  `json:"name"`                // GPU型号名称
	MemoryTotal int64   `json:"memory_total"`        // 显存总量(字节)
	MemoryUsed  int64   `json:"memory_used"`         // 显存已用(字节)
	Utilization float64 `json:"utilization"`         // GPU使用率(%)
	Temperature int     `json:"temperature"`         // GPU温度(°C)
}

// 保持向后兼容的旧GPUReport结构
type GPUReport struct {
	Name  string  `json:"name,omitempty"`
	Usage float64 `json:"usage,omitempty"`
}

type RamReport struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

type LoadReport struct {
	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`
}

type DiskReport struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

type NetworkReport struct {
	Up        int64 `json:"up"`
	Down      int64 `json:"down"`
	TotalUp   int64 `json:"totalUp"`
	TotalDown int64 `json:"totalDown"`
	// BootID 标识 agent 本次开机（每次重启变化）。带上它时 TotalUp/TotalDown
	// 是"原始累计计数"（内核自开机以来，重启清零），周期归属与月结由 hub 侧
	// 续算；老 agent 不带此字段，hub 走 records 基线兼容路径。review-2026-10-05
	BootID string `json:"bootId,omitempty"`
}

type ConnectionsReport struct {
	TCP int `json:"tcp"`
	UDP int `json:"udp"`
}
