package models

type Task struct {
	TaskId      string       `json:"task_id" gorm:"type:varchar(36);primaryKey;unique"`
	Clients     StringArray  `json:"clients" gorm:"type:longtext"`
	Command     string       `json:"command" gorm:"type:text"`
	Reason      string       `json:"reason" gorm:"type:text"`
	RiskLevel   string       `json:"risk_level" gorm:"type:varchar(16)"`
	RequestedBy string       `json:"requested_by" gorm:"type:varchar(36);index"`
	RequestIP   string       `json:"request_ip" gorm:"type:varchar(45)"`
	CreatedAt   LocalTime    `json:"created_at" gorm:"type:timestamp;index"` // review-2026-12-10: index for retention cleanup
	Results     []TaskResult `json:"results,omitempty" gorm:"foreignKey:TaskId;references:TaskId;constraint:OnDelete:CASCADE,OnUpdate:CASCADE"`
}

type TaskResult struct {
	TaskId     string     `json:"task_id" gorm:"type:varchar(36);uniqueIndex:idx_task_client"`
	Client     string     `json:"client" gorm:"type:varchar(36);uniqueIndex:idx_task_client"`
	ClientInfo Client     `json:"client_info" gorm:"foreignKey:Client;references:UUID;constraint:OnDelete:CASCADE,OnUpdate:CASCADE"`
	Result     string     `json:"result" gorm:"type:longtext"`
	ExitCode   *int       `json:"exit_code" gorm:"type:int"`
	FinishedAt *LocalTime `json:"finished_at" gorm:"type:timestamp"`
	CreatedAt  LocalTime  `json:"created_at" gorm:"type:timestamp;index"` // review-2026-12-10: index for retention cleanup
}
