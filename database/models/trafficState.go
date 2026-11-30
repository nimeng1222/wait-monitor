package models

// TrafficState 是 hub 侧每节点的流量状态机状态（流量事实源从 agent 上收到
// hub）。agent 只上报原始累计计数 + bootId；这里保存"基线计数 + 当前周期
// 已累计用量"，使 agent 重启（计数清零）与网卡计数回退都不丢、不重。
// review-2026-10-05
type TrafficState struct {
	// ClientUUID 对应 clients.uuid，一对一。
	ClientUUID string `json:"client_uuid" gorm:"type:varchar(36);primaryKey"`
	// BootID 最近一次观测到的 agent 开机标识；空表示尚未见过带 bootId 的上报。
	BootID string `json:"boot_id" gorm:"type:varchar(64)"`
	// BaselineUp/BaselineDown 是上次对齐时的原始累计计数（= 最近一次已入账的
	// 原始读数）。cycle 用量 = CycleUp/CycleDown 累计值。
	BaselineUp   int64 `json:"baseline_up" gorm:"type:bigint"`
	BaselineDown int64 `json:"baseline_down" gorm:"type:bigint"`
	// CycleUp/CycleDown 是当前周期（或无周期时的生命周期）已累计用量，恒非负。
	CycleUp   int64 `json:"cycle_up" gorm:"type:bigint"`
	CycleDown int64 `json:"cycle_down" gorm:"type:bigint"`
	// CycleStart 是当前周期窗口起点；HasCycle=false 表示节点未配置周期
	// （TrafficResetType=none 等），用量按生命周期持续累计。
	CycleStart LocalTime `json:"cycle_start" gorm:"type:timestamp"`
	HasCycle   bool      `json:"has_cycle" gorm:"default:false"`
	// LastReportAt is the server-assigned report timestamp in Unix nanoseconds.
	// Keep it separate from UpdatedAt (the persistence time) and LocalTime's
	// database precision so stale snapshots cannot rewind the baseline or boot.
	// review-2026-10-23 R03
	LastReportAt int64     `json:"last_report_at" gorm:"not null;default:0"`
	UpdatedAt    LocalTime `json:"updated_at"`
}
