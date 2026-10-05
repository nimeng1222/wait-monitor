// Package publicnode 定义公开节点列表（GET /api/nodes 与 JSON-RPC common:getNodes
// 的非 admin 分支）的出参白名单 DTO。
//
// 历史实现直接返回 models.Client 并逐字段赋空敏感值（IPv4/IPv6/Remark/Version/Token），
// 模式是"黑名单"：models.Client 未来新增敏感字段会自动泄漏进公开响应。改为白名单 DTO
// 后，只有在这里显式声明的字段才会序列化；新增字段默认不公开，必须经审查后手动加入。
//
// 依赖方向：本包只依赖 database/models。api/public 与 api/jsonRpc 都可以导入它
// （api/public 的 mjpeg.go 已导入 api/jsonRpc，DTO 不能放进 api/public，否则成环）。
package publicnode

import (
	"github.com/wait/wait/database/models"
)

// Node 是公开节点列表的单个条目。JSON 键名与 models.Client 保持一致，
// 前端（home / node-detail）已消费的字段全部保留；刻意排除的字段：
// Name（agent 上报的主机名）、IPv4、IPv6、Remark（私有备注）、Token、Version
// （agent 二进制版本）。PublicRemark 是设计为公开的备注，保留。
type Node struct {
	UUID             string           `json:"uuid,omitempty"`
	CpuName          string           `json:"cpu_name"`
	Virtualization   string           `json:"virtualization"`
	Arch             string           `json:"arch"`
	CpuCores         int              `json:"cpu_cores"`
	OS               string           `json:"os"`
	KernelVersion    string           `json:"kernel_version"`
	GpuName          string           `json:"gpu_name"`
	Region           string           `json:"region"`
	PublicRemark     string           `json:"public_remark,omitempty"`
	MemTotal         int64            `json:"mem_total"`
	SwapTotal        int64            `json:"swap_total"`
	DiskTotal        int64            `json:"disk_total"`
	Weight           int              `json:"weight"`
	Price            float64          `json:"price"`
	BillingCycle     int              `json:"billing_cycle"`
	AutoRenewal      bool             `json:"auto_renewal"`
	Currency         string           `json:"currency"`
	PurchaseDate     models.LocalTime `json:"purchase_date"`
	ExpiredAt        models.LocalTime `json:"expired_at"`
	Group            string           `json:"group"`
	Tags             string           `json:"tags"`
	Hidden           bool             `json:"hidden"`
	TrafficLimit     int64            `json:"traffic_limit"`
	TrafficLimitType string           `json:"traffic_limit_type"`
	TrafficResetType string           `json:"traffic_reset_type"`
	CreatedAt        models.LocalTime `json:"created_at"`
	UpdatedAt        models.LocalTime `json:"updated_at"`
}

// FromClient 把 models.Client 显式逐字段拷贝为公开 DTO。
// 刻意不使用结构体整体赋值/嵌入：那会让未来新增字段静默进入白名单，
// 使本包的"默认不公开"承诺失效。
func FromClient(c models.Client) Node {
	return Node{
		UUID:             c.UUID,
		CpuName:          c.CpuName,
		Virtualization:   c.Virtualization,
		Arch:             c.Arch,
		CpuCores:         c.CpuCores,
		OS:               c.OS,
		KernelVersion:    c.KernelVersion,
		GpuName:          c.GpuName,
		Region:           c.Region,
		PublicRemark:     c.PublicRemark,
		MemTotal:         c.MemTotal,
		SwapTotal:        c.SwapTotal,
		DiskTotal:        c.DiskTotal,
		Weight:           c.Weight,
		Price:            c.Price,
		BillingCycle:     c.BillingCycle,
		AutoRenewal:      c.AutoRenewal,
		Currency:         c.Currency,
		PurchaseDate:     c.PurchaseDate,
		ExpiredAt:        c.ExpiredAt,
		Group:            c.Group,
		Tags:             c.Tags,
		Hidden:           c.Hidden,
		TrafficLimit:     c.TrafficLimit,
		TrafficLimitType: c.TrafficLimitType,
		TrafficResetType: c.TrafficResetType,
		CreatedAt:        c.CreatedAt,
		UpdatedAt:        c.UpdatedAt,
	}
}

// FromClients 批量转换。
func FromClients(clients []models.Client) []Node {
	nodes := make([]Node, 0, len(clients))
	for _, c := range clients {
		nodes = append(nodes, FromClient(c))
	}
	return nodes
}
