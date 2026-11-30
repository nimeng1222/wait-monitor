package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/oauth/factory"
	"gorm.io/gorm"
)

var (
	currentProvider factory.IOidcProvider
	mu              = sync.Mutex{}
	once            = sync.Once{}
)

const defaultProviderName = "github"

func CurrentProvider() factory.IOidcProvider {
	mu.Lock()
	defer mu.Unlock()
	if currentProvider == nil {
		if provider, err := buildProvider(defaultProviderName, "{}"); err == nil {
			currentProvider = provider
		} else {
			log.Printf("Failed to initialize default OIDC provider %s: %v", defaultProviderName, err)
		}
	}
	return currentProvider
}

func LoadProvider(name string, configJson string) error {
	mu.Lock()
	defer mu.Unlock()

	nextProvider, err := buildProvider(name, configJson)
	if err != nil {
		return err
	}

	if currentProvider != nil {
		if err := currentProvider.Destroy(); err != nil {
			log.Printf("Failed to destroy provider %s: %v", currentProvider.GetName(), err)
		}
	}
	currentProvider = nextProvider
	return nil
}

func buildProvider(name string, configJson string) (factory.IOidcProvider, error) {
	constructor, exists := factory.GetConstructor(name)
	if !exists {
		return nil, fmt.Errorf("provider %s not found", name)
	}

	provider := constructor()
	if provider == nil {
		return nil, fmt.Errorf("provider %s constructor returned nil", name)
	}

	if err := json.Unmarshal([]byte(configJson), provider.GetConfiguration()); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config for provider %s: %w", name, err)
	}

	if err := provider.Init(); err != nil {
		return nil, fmt.Errorf("failed to initialize provider %s: %w", name, err)
	}

	return provider, nil
}

func Initialize() error {
	once.Do(func() {
		// review-2026-11-30 P1-7: encrypt legacy plaintext oidc_providers rows on startup.
		if err := database.MigrateLegacyOidcSecrets(); err != nil {
			log.Printf("Failed to migrate legacy OIDC secrets: %v", err)
		}
		all := factory.GetAllOidcProviders()
		for _, provider := range all {
			if _, err := database.GetOidcConfigByName(provider.GetName()); err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				// review-2026-11-30 P1-7: never overwrite existing rows on decrypt or DB errors;
				// only seed defaults when the row genuinely does not exist.
				log.Printf("Skipping default OIDC config seed for provider %s: %v", provider.GetName(), err)
				continue
			}
			// 如果数据库中没有该提供者的配置，则保存默认配置
			config := provider.GetConfiguration()
			configBytes, err := json.Marshal(config)
			if err != nil {
				log.Printf("Failed to marshal config for provider %s: %v", provider.GetName(), err)
				return
			}
			if err := database.SaveOidcConfig(&models.OidcProvider{
				Name:     provider.GetName(),
				Addition: string(configBytes),
			}); err != nil {
				log.Printf("Failed to save default config for provider %s: %v", provider.GetName(), err)
				return
			}
		}
	})
	cfg, _ := config.GetAs[string](config.OAuthProviderKey, "github")
	if cfg == "" || cfg == "none" {
		LoadProvider(defaultProviderName, "{}")
		return nil
	}
	provider, err := database.GetOidcConfigByName(cfg)
	if err != nil {
		// 如果没有找到配置，使用github provider
		LoadProvider(defaultProviderName, "{}")
		return nil
	}
	err = LoadProvider(provider.Name, provider.Addition)
	if err != nil {
		log.Printf("Failed to load OIDC provider %s: %v", provider.Name, err)
		return err
	}
	return nil
}
