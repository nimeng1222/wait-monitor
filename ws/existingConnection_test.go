package ws

import (
	"testing"
	"time"
)

func TestKeepAlivePresenceExpiresByElapsedTime(t *testing.T) {
	mu.Lock()
	presenceOnly = make(map[string]presenceState)
	mu.Unlock()

	KeepAlivePresence("presence-elapsed-user", 1, 20*time.Millisecond)
	online := GetAllOnlineUUIDs()
	found := false
	for _, uuid := range online {
		if uuid == "presence-elapsed-user" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected fresh presence entry to be online")
	}

	time.Sleep(35 * time.Millisecond)
	online = GetAllOnlineUUIDs()
	for _, uuid := range online {
		if uuid == "presence-elapsed-user" {
			t.Fatal("expected expired presence entry to be purged")
		}
	}
}
