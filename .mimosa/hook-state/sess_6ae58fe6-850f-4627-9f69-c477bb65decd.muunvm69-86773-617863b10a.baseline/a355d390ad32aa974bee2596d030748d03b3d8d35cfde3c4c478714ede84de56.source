package email

import (
	"github.com/wait/wait/utils/messageSender/factory"
)

type Addition struct {
	Host         string `json:"host" required:"true"`
	Port         int    `json:"port" required:"true" default:"587"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	Sender       string `json:"sender"`
	Receiver     string `json:"receiver"`
	UseSSL       bool   `json:"use_ssl" default:"false"`
	UseLoginAuth bool   `json:"use_login_auth" default:"false" help:"Use LOGIN authentication method instead of PLAIN. Enable this if you encounter authentication errors with Microsoft (Outlook/Office365), NetEase (163.com), or other email providers"`
}

// CredentialFields 声明 SMTP 登录名：名称启发式只覆盖 password，username
// 同样属于凭据，需要显式声明才会被加密与脱敏。
func (e *EmailSender) CredentialFields() []string {
	return []string{"username", "password"}
}

func init() {
	factory.RegisterMessageSender(func() factory.IMessageSender {
		return &EmailSender{}
	})
}
