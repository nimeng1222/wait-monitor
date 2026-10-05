package messageSender

import (
	"encoding/json"
	"fmt"

	"github.com/wait/wait/utils/messageSender/factory"
)

// LoadProvider registers one provider instance under its name. The historical
// single-provider semantics are preserved for the legacy notification_method
// configuration: the provider is loaded (and reloadable) under its own name.
func LoadProvider(name string, addition string) error {
	if err := RegisterProviderInstance(name, addition); err != nil {
		return err
	}
	return nil
}

// GetProviderConfiguration returns the default configuration template for a
// provider as a generic map, used by the admin form renderer.
func GetProviderConfiguration(name string) (map[string]interface{}, error) {
	constructor, exists := factory.GetConstructor(name)
	if !exists {
		return nil, fmt.Errorf("message sender provider not found: %s", name)
	}

	provider := constructor()
	config := provider.GetConfiguration()

	// 将配置转换为map
	configBytes, err := marshalProviderConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal configuration: %w", err)
	}

	var configMap map[string]interface{}
	if err := json.Unmarshal([]byte(configBytes), &configMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal configuration: %w", err)
	}

	return configMap, nil
}

// jsonUnmarshalProvider decodes an addition document into a provider's
// configuration struct.
func jsonUnmarshalProvider(provider factory.IMessageSender, addition string) error {
	return json.Unmarshal([]byte(addition), provider.GetConfiguration())
}
