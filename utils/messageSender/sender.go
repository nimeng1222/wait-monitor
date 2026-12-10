package messageSender

import (
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender/factory"
)

var (
	initializeMu   sync.Mutex
	initializeOnce sync.Once
)

// Initialize loads every channel the running configuration references: the
// legacy notification_method provider plus all providers used by notification
// routes. Missing channels are logged, never fatal.
// review-2026-11-30: serialize initialization and run MigrateProviderCredentials
// synchronously before RegisterProviderInstance so startup migration cannot race
// with concurrent provider registration or credential reads.
func Initialize() {
	initializeMu.Lock()
	defer initializeMu.Unlock()

	initializeOnce.Do(func() {
		if _, err := MigrateProviderCredentials(); err != nil {
			log.Printf("message sender credential migration failed: %v", err)
		}
		LoadRouteProviders()
	})

	NotificationMethod, _ := config.GetAs[string](config.NotificationMethodKey, "none")
	if NotificationMethod == "" || NotificationMethod == "none" {
		ensureEmptyProvider()
		return
	}
	senderConfig, err := database.GetMessageSenderConfigByName(NotificationMethod)
	if err != nil {
		ensureEmptyProvider()
		return
	}
	if err := RegisterProviderInstance(NotificationMethod, senderConfig.Addition); err != nil {
		log.Printf("Failed to load message sender provider %s: %v", NotificationMethod, err)
		ensureEmptyProvider()
	}
}

// LoadRouteProviders registers every provider referenced by a notification
// route so multiple channels can coexist in one process.
func LoadRouteProviders() {
	for _, route := range database.ListNotificationRoutes() {
		for _, name := range append(append([]string{}, route.Providers...), route.EscalationProviders...) {
			if _, ok := ProviderInstance(name); ok {
				continue
			}
			stored, err := database.GetMessageSenderConfigByName(name)
			if err != nil {
				log.Printf("Notification route references provider %s without stored configuration", name)
				continue
			}
			if err := RegisterProviderInstance(name, stored.Addition); err != nil {
				log.Printf("Failed to load route provider %s: %v", name, err)
			}
		}
	}
}

// ensureEmptyProvider keeps a no-op sender registered for the legacy "none"
// configuration, mirroring the previous single-channel behaviour.
func ensureEmptyProvider() {
	if _, ok := ProviderInstance("empty"); ok {
		return
	}
	constructor, exists := factory.GetConstructor("empty")
	if !exists {
		return
	}
	provider := constructor()
	if err := provider.Init(); err != nil {
		log.Printf("Failed to initialize empty message sender: %v", err)
		return
	}
	providerMu.Lock()
	providerRegistry["empty"] = provider
	providerMu.Unlock()
}

const maxNotificationTemplateBytes = 8 * 1024 // 8 KiB

func parseTemplate(messageTemplate string, event models.EventMessage) string {
	if len(messageTemplate) > maxNotificationTemplateBytes {
		messageTemplate = messageTemplate[:maxNotificationTemplateBytes]
	}
	// Aggregate client names. If Name is empty, fall back to UUID.
	clientNames := make([]string, 0, len(event.Clients))
	for _, c := range event.Clients {
		name := c.Name
		if strings.TrimSpace(name) == "" {
			// fallback to UUID when name is not set
			name = c.UUID
		}
		clientNames = append(clientNames, name)
	}
	joinedClients := strings.Join(clientNames, ", ")

	// review-2026-12-10: use single-pass strings.NewReplacer so values containing
	// placeholder syntax (e.g. "{{client}}" inside Message) cannot be re-expanded.
	replacer := strings.NewReplacer(
		"{{event}}", event.Event,
		"{{client}}", joinedClients,
		"{{time}}", event.Time.Format(time.RFC3339),
		"{{message}}", event.Message,
		"{{emoji}}", event.Emoji,
	)
	return replacer.Replace(messageTemplate)
}

// marshalProviderConfig JSON-encodes a provider configuration pointer.
func marshalProviderConfig(config factory.Configuration) (string, error) {
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
