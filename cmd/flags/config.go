package flags

var (
	// 数据库配置（仅支持 SQLite；MySQL 后端从未完成，相关 flag/env 已移除）
	DatabaseType string // 数据库类型：sqlite
	DatabaseFile string // SQLite数据库文件路径

	Listen string
)
