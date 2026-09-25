package admin

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/messageSender/factory"
)

func GetMessageSenderProvider(c *gin.Context) {
	provider := c.Query("provider")
	if provider != "" {
		// 如果指定了provider，返回单个提供者的配置
		config, err := database.GetMessageSenderConfigByName(provider)
		if err != nil {
			api.RespondErrorInternal(c, 404, "Provider not found", err)
			return
		}
		// 凭据永不回显：敏感字段（provider 声明 ∪ 名称启发式）替换为掩码哨兵，
		// 前端原样回传即代表"未修改"。masked_fields 让前端知道哪些字段是凭据，
		// 即使字段名不含 secret/token/key/password（如 webhook 的 url）。
		masked, maskedFields, err := messageSender.MaskSensitiveFields(config.Name, config.Addition)
		if err != nil {
			api.RespondErrorInternal(c, 500, "Failed to sanitize provider configuration", err)
			return
		}
		configured, err := messageSender.HasConfiguredSecrets(config.Name, config.Addition)
		if err != nil {
			api.RespondErrorInternal(c, 500, "Failed to sanitize provider configuration", err)
			return
		}
		api.RespondSuccess(c, gin.H{
			"name":               config.Name,
			"addition":           masked,
			"secrets_configured": configured,
			"masked_fields":      maskedFields,
		})
		return
	}
	// 否则返回所有提供者的配置项模板
	providers := factory.GetSenderConfigs()
	if len(providers) == 0 {
		api.RespondError(c, 404, "No message sender providers found")
		return
	}
	api.RespondSuccess(c, providers)
}

func SetMessageSenderProvider(c *gin.Context) {
	var senderConfig models.MessageSenderProvider
	if err := c.ShouldBindJSON(&senderConfig); err != nil {
		api.RespondErrorInternal(c, 400, "Invalid configuration", err)
		return
	}
	if senderConfig.Name == "" {
		api.RespondError(c, 400, "Provider name is required")
		return
	}
	_, exists := factory.GetConstructor(senderConfig.Name)
	if !exists {
		api.RespondError(c, 404, "Provider not found: "+senderConfig.Name)
		return
	}
	addition := senderConfig.Addition
	// 掩码哨兵代表"该字段未修改"：与库里旧值合并，避免把掩码当成新密码落库。
	if existing, err := database.GetMessageSenderConfigByName(senderConfig.Name); err == nil {
		merged, err := messageSender.MergeMaskedSecrets(existing.Addition, addition)
		if err != nil {
			api.RespondErrorInternal(c, 400, "Invalid configuration", err)
			return
		}
		addition = merged
	}
	// 敏感字段入库前加密（secretstore AES-GCM），与 OpenAI relay 同一把密钥。
	// 加密范围由 provider 凭据元数据决定，覆盖 webhook URL / Authorization header
	// 等名称启发式漏掉的字段（R3）。
	encrypted, _, err := messageSender.EncryptSensitiveFields(senderConfig.Name, addition)
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to protect provider credentials", err)
		return
	}
	senderConfig.Addition = encrypted
	if err := database.SaveMessageSenderConfig(&senderConfig); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to save message sender provider configuration", err)
		return
	}
	// 单例语义下"正在使用才重载"；实例池语义下任何保存都刷新该渠道实例，
	// 因为路由规则随时可能引用它。
	if err := messageSender.RegisterProviderInstance(senderConfig.Name, senderConfig.Addition); err != nil {
		api.RespondErrorInternal(c, 500, "Failed to load message sender provider", err)
		return
	}
	api.RespondSuccess(c, gin.H{"message": "Message sender provider set successfully"})
}
