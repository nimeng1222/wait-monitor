package messageSender

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender/factory"
)

// mockSender is an injectable provider used instead of any real transport.
// No test in this package performs a real webhook send.
type mockSender struct {
	name string

	mu        sync.Mutex
	calls     []models.EventMessage
	textCalls []string
	failUntil int // fail the first N send attempts
	failWith  error
	panics    bool
	block     chan struct{} // when non-nil, sends wait on it
}

func newMockSender(name string) *mockSender {
	return &mockSender{name: name, failWith: errors.New("mock provider failure")}
}

func (m *mockSender) GetName() string { return m.name }

func (m *mockSender) GetConfiguration() factory.Configuration {
	return &struct {
		Token string `json:"token"`
	}{}
}

func (m *mockSender) Init() error    { return nil }
func (m *mockSender) Destroy() error { return nil }

func (m *mockSender) SendTextMessage(message, title string) error {
	m.mu.Lock()
	m.textCalls = append(m.textCalls, title+"|"+message)
	attempt := len(m.textCalls)
	block := m.block
	panics := m.panics
	failUntil := m.failUntil
	failWith := m.failWith
	m.mu.Unlock()
	if panics {
		panic("mock provider panic")
	}
	if block != nil {
		<-block
	}
	if attempt <= failUntil {
		return failWith
	}
	return nil
}

// SendEvent makes the mock an IEventMessageSender, matching providers like
// Telegram that receive structured events.
func (m *mockSender) SendEvent(event models.EventMessage) error {
	m.mu.Lock()
	m.calls = append(m.calls, event)
	attempt := len(m.calls)
	block := m.block
	panics := m.panics
	failUntil := m.failUntil
	failWith := m.failWith
	m.mu.Unlock()
	if panics {
		panic("mock provider panic")
	}
	if block != nil {
		<-block
	}
	if attempt <= failUntil {
		return failWith
	}
	return nil
}

func (m *mockSender) attemptCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls) + len(m.textCalls)
}

func (m *mockSender) received() []models.EventMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]models.EventMessage, len(m.calls))
	copy(out, m.calls)
	return out
}

func registerMockProvider(t *testing.T, name string) {
	t.Helper()
	factory.RegisterMessageSender(func() factory.IMessageSender {
		return &mockSender{name: name, failWith: errors.New("mock provider failure")}
	})
	t.Cleanup(func() { delete(factory.GetAllMessageSenders(), name) })
}

func installMock(t *testing.T, name string, sender factory.IMessageSender) {
	t.Helper()
	providerMu.Lock()
	previous, existed := providerRegistry[name]
	providerRegistry[name] = sender
	providerMu.Unlock()
	t.Cleanup(func() {
		providerMu.Lock()
		if existed {
			providerRegistry[name] = previous
		} else {
			delete(providerRegistry, name)
		}
		providerMu.Unlock()
	})
}

// setupRouterDB initializes the shared database singleton for tests that touch
// stored provider configurations or routes.
func setupRouterDB(t *testing.T) {
	t.Helper()
	if flags.DatabaseFile == "" {
		flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	}
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM message_sender_providers")
		db.Exec("DELETE FROM notification_routes")
	})
}

// saveProviderRow writes one stored provider configuration.
func saveProviderRow(t *testing.T, name, addition string) error {
	t.Helper()
	return database.SaveMessageSenderConfig(&models.MessageSenderProvider{Name: name, Addition: addition})
}

// useRoute installs a route resolver stub and returns the route it resolves.
func useRoute(t *testing.T, route models.NotificationRoute) {
	t.Helper()
	previous := routeResolver
	routeResolver = func(source, ruleID string) (models.NotificationRoute, bool) {
		if source == route.Source {
			return route, true
		}
		return models.NotificationRoute{}, false
	}
	t.Cleanup(func() { routeResolver = previous })
}

// disableLegacyChain removes the single-channel fallback so a test only sees
// the configured routes.
func disableLegacyChain(t *testing.T) {
	t.Helper()
	previous := legacyChainFunc
	legacyChainFunc = func() []string { return nil }
	t.Cleanup(func() { legacyChainFunc = previous })
}

// plainMockSender is a provider WITHOUT IEventMessageSender: it only accepts
// plain text, so it exercises the template-rendering branch of safeSend.
type plainMockSender struct {
	mu    sync.Mutex
	name  string
	calls []string
	fail  error
}

func newPlainMockSender(name string) *plainMockSender {
	return &plainMockSender{name: name}
}

func (m *plainMockSender) GetName() string { return m.name }

func (m *plainMockSender) GetConfiguration() factory.Configuration {
	return &struct {
		URL string `json:"url"`
	}{}
}

func (m *plainMockSender) Init() error    { return nil }
func (m *plainMockSender) Destroy() error { return nil }

func (m *plainMockSender) SendTextMessage(message, title string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, title+"\x00"+message)
	if m.fail != nil {
		return m.fail
	}
	return nil
}

func (m *plainMockSender) receivedMessages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	copy(out, m.calls)
	return out
}
