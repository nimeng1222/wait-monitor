package models

// Subscription 独立的订阅记录模型，用于管理 CodingPlan 等非节点类订阅
// 与 Client 模型完全独立，一个订阅不对应任何监控节点
type Subscription struct {
	ID               uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	SubscriptionName string    `json:"subscription_name" gorm:"type:varchar(100);not null;default:''"` // 订阅名称，如 "CodingPlan Pro"
	PlanName         string    `json:"plan_name" gorm:"type:varchar(100);not null;default:''"`         // 套餐名称，如 "Monthly 50GB"
	Price            float64   `json:"price" gorm:"default:0"`                                         // 续费价格
	BillingCycle     int       `json:"billing_cycle"`                                                  // 计费周期（天数），-1 表示一次性/买断
	Currency         string    `json:"currency" gorm:"type:varchar(20);default:'$'"`                   // 币种符号
	AutoRenewal      bool      `json:"auto_renewal" gorm:"default:false"`                              // 是否自动续费
	NextRenewalAt    LocalTime `json:"next_renewal_at" gorm:"type:timestamp"`                          // 下次续费时间
	CreatedAt        LocalTime `json:"created_at"`
	UpdatedAt        LocalTime `json:"updated_at"`
}
