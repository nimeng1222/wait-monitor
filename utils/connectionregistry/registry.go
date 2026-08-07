package connectionregistry

import "sync"

type callback func()

type keyedRegistry struct {
	mu      sync.Mutex
	nextID  uint64
	entries map[string]map[uint64]callback
}

func (r *keyedRegistry) register(key string, revoke callback) func() {
	if key == "" || revoke == nil {
		return func() {}
	}

	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[string]map[uint64]callback)
	}
	r.nextID++
	id := r.nextID
	if r.entries[key] == nil {
		r.entries[key] = make(map[uint64]callback)
	}
	r.entries[key][id] = revoke
	r.mu.Unlock()

	return func() {
		r.mu.Lock()
		if callbacks := r.entries[key]; callbacks != nil {
			delete(callbacks, id)
			if len(callbacks) == 0 {
				delete(r.entries, key)
			}
		}
		r.mu.Unlock()
	}
}

func (r *keyedRegistry) revoke(key string) {
	if key == "" {
		return
	}

	r.mu.Lock()
	callbacksByID := r.entries[key]
	delete(r.entries, key)
	callbacks := make([]callback, 0, len(callbacksByID))
	for _, revoke := range callbacksByID {
		callbacks = append(callbacks, revoke)
	}
	r.mu.Unlock()

	for _, revoke := range callbacks {
		revoke()
	}
}

func (r *keyedRegistry) revokeAll() {
	r.mu.Lock()
	callbacks := make([]callback, 0)
	for _, callbacksByID := range r.entries {
		for _, revoke := range callbacksByID {
			callbacks = append(callbacks, revoke)
		}
	}
	r.entries = make(map[string]map[uint64]callback)
	r.mu.Unlock()

	for _, revoke := range callbacks {
		revoke()
	}
}

var (
	agentConnections        keyedRegistry
	adminSessionConnections keyedRegistry
	adminUserConnections    keyedRegistry
	apiKeyAdminConnections  keyedRegistry
)

// RegisterAgent registers a live connection that must be closed when an
// agent's token is rotated or the agent is deleted.
func RegisterAgent(uuid string, revoke func()) func() {
	return agentConnections.register(uuid, revoke)
}

func RevokeAgent(uuid string) {
	agentConnections.revoke(uuid)
}

// RegisterAdmin registers a live admin connection under both its session and
// user. The returned function removes both registrations and is idempotent.
func RegisterAdmin(sessionID, userUUID string, revoke func()) func() {
	releaseSession := adminSessionConnections.register(sessionID, revoke)
	releaseUser := adminUserConnections.register(userUUID, revoke)
	var once sync.Once
	return func() {
		once.Do(func() {
			releaseSession()
			releaseUser()
		})
	}
}

func RevokeAdminSession(sessionID string) {
	adminSessionConnections.revoke(sessionID)
}

func RevokeAdminUser(userUUID string) {
	adminUserConnections.revoke(userUUID)
}

func RevokeAllAdmins() {
	// A connection may be present in both indexes. Connection close callbacks
	// are expected to be idempotent (websocket.Close and context cancel are).
	adminSessionConnections.revokeAll()
	adminUserConnections.revokeAll()
}

func RegisterAPIKeyAdmin(revoke func()) func() {
	return apiKeyAdminConnections.register("api-key", revoke)
}

func RevokeAPIKeyAdmins() {
	apiKeyAdminConnections.revoke("api-key")
}
