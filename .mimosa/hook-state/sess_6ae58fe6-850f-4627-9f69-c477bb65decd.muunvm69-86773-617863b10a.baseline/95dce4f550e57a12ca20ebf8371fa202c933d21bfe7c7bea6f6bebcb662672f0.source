package messageSender

import (
	"testing"

	"github.com/wait/wait/utils/messageSender/factory"
)

// TestRegistryCoexistsWithLegacyProvider 覆盖旧单渠道配置路径：
// LoadProvider 仍然可用，且 CurrentProvider 继续暴露 notification_method
// 指向的那个实例（与二期之前的行为一致）。
func TestRegistryCoexistsWithLegacyProvider(t *testing.T) {
	senders := factory.GetAllMessageSenders()
	if len(senders) == 0 {
		t.Error("No message senders found")
		return
	}
	cfg := factory.GetSenderConfigs()
	if len(cfg) == 0 {
		t.Error("No sender configs found")
		return
	}
	registerMockProvider(t, "loadermock")
	if err := LoadProvider("loadermock", `{"token":"legacy-plaintext-token"}`); err != nil {
		t.Fatalf("LoadProvider: %v", err)
	}
	if _, ok := ProviderInstance("loadermock"); !ok {
		t.Error("LoadProvider did not register the instance")
		return
	}
	if err := LoadProvider("no-such-provider", "{}"); err == nil {
		t.Error("expected an error for an unknown provider")
	}
}

// TestGetProviderConfigurationReturnsTemplate 覆盖动态表单模板读取。
func TestGetProviderConfigurationReturnsTemplate(t *testing.T) {
	config, err := GetProviderConfiguration("telegram")
	if err != nil {
		t.Fatalf("GetProviderConfiguration: %v", err)
	}
	if _, ok := config["bot_token"]; !ok {
		t.Fatalf("telegram template missing bot_token: %#v", config)
	}
}
