package factory

import "github.com/wait/wait/database/models"

type IMessageSender interface {
	GetName() string
	// 请务必返回 &Configuration{} 的指针
	GetConfiguration() Configuration
	SendTextMessage(message, title string) error
	Init() error
	Destroy() error
}

// IEventMessageSender 是可选接口,如果实现则可以接收结构化的事件消息
type IEventMessageSender interface {
	SendEvent(event models.EventMessage) error
}

// CredentialFieldReporter 是可选接口：provider 显式声明哪些配置字段存的是凭据。
// 名称启发式（secret/token/key/password）覆盖不到"URL 内嵌 token"、
// "Authorization header"这类字段（例如 webhook 的 url/headers），需要 provider
// 自己声明，凭据加解密与 API 脱敏都以声明 ∪ 启发式为准。
type CredentialFieldReporter interface {
	CredentialFields() []string
}

type Configuration interface{}

type MessageSenderConstructor func() IMessageSender
