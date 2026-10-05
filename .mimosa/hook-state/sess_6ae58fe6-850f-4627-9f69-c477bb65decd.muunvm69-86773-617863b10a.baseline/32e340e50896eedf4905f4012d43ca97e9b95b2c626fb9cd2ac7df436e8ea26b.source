package ws

import (
	"testing"
	"time"

	"github.com/wait/wait/common"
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

func TestIsOnline(t *testing.T) {
	mu.Lock()
	presenceOnly = make(map[string]presenceState)
	connectedClients = make(map[string]*SafeConn)
	mu.Unlock()

	// Set a presence entry
	KeepAlivePresence("test-uuid", 1, 10*time.Second)
	if !IsOnline("test-uuid") {
		t.Error("expected test-uuid to be online")
	}
	if IsOnline("nonexistent-uuid") {
		t.Error("expected nonexistent-uuid to be offline")
	}
}

func TestIsOnlineExpired(t *testing.T) {
	mu.Lock()
	presenceOnly = make(map[string]presenceState)
	mu.Unlock()

	KeepAlivePresence("will-expire", 1, 20*time.Millisecond)
	if !IsOnline("will-expire") {
		t.Error("expected fresh entry to be online")
	}
	time.Sleep(35 * time.Millisecond)
	if IsOnline("will-expire") {
		t.Error("expected expired entry to be offline")
	}
}

func TestGetLatestReportByUUID(t *testing.T) {
	mu.Lock()
	latestReport = make(map[string]*common.Report)
	mu.Unlock()

	report := &common.Report{CPU: common.CPUReport{Usage: 42.0}}
	SetLatestReport("target-uuid", report)

	got, ok := GetLatestReportByUUID("target-uuid")
	if !ok {
		t.Fatal("expected target-uuid to be found")
	}
	if got.CPU.Usage != 42.0 {
		t.Errorf("expected CPU.Usage=42, got %v", got.CPU.Usage)
	}

	_, ok = GetLatestReportByUUID("nonexistent")
	if ok {
		t.Error("expected nonexistent to not be found")
	}
}

func TestGetOnlineUUIDsReadOnly(t *testing.T) {
	mu.Lock()
	presenceOnly = make(map[string]presenceState)
	connectedClients = make(map[string]*SafeConn)
	mu.Unlock()

	KeepAlivePresence("read-only-uuid", 1, 10*time.Second)

	online := GetOnlineUUIDsReadOnly()
	found := false
	for _, uuid := range online {
		if uuid == "read-only-uuid" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected read-only-uuid in online list")
	}

	// 过期 presence 应按 TTL 过滤掉（僵尸在线，M-1），但条目本身不被删除（只读语义）
	KeepAlivePresence("read-only-expired", 2, 20*time.Millisecond)
	time.Sleep(35 * time.Millisecond)
	online = GetOnlineUUIDsReadOnly()
	for _, uuid := range online {
		if uuid == "read-only-expired" {
			t.Error("expected expired presence entry to be filtered out")
		}
	}
	mu.RLock()
	_, stillThere := presenceOnly["read-only-expired"]
	mu.RUnlock()
	if !stillThere {
		t.Error("expected read-only path to keep (not delete) the expired entry")
	}
}
