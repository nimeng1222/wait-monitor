package connectionregistry

import (
	"sync/atomic"
	"testing"
)

func TestAgentRevokeAndRelease(t *testing.T) {
	var calls atomic.Int32
	release := RegisterAgent("agent-1", func() { calls.Add(1) })
	RevokeAgent("agent-1")
	RevokeAgent("agent-1")
	release()
	if got := calls.Load(); got != 1 {
		t.Fatalf("revoke callback calls = %d, want 1", got)
	}
}

func TestAdminRegistrationsCanBeRevokedBySessionOrUser(t *testing.T) {
	var sessionCalls atomic.Int32
	release := RegisterAdmin("session-1", "user-1", func() { sessionCalls.Add(1) })
	RevokeAdminSession("session-1")
	release()
	if got := sessionCalls.Load(); got != 1 {
		t.Fatalf("session revoke callback calls = %d, want 1", got)
	}

	var userCalls atomic.Int32
	RegisterAdmin("session-2", "user-2", func() { userCalls.Add(1) })
	RevokeAdminUser("user-2")
	if got := userCalls.Load(); got != 1 {
		t.Fatalf("user revoke callback calls = %d, want 1", got)
	}
}

func TestAPIKeyAdminConnectionsAreRevokedOnRotation(t *testing.T) {
	var calls atomic.Int32
	RegisterAPIKeyAdmin(func() { calls.Add(1) })
	RevokeAPIKeyAdmins()
	RevokeAPIKeyAdmins()
	if got := calls.Load(); got != 1 {
		t.Fatalf("API key revoke callback calls = %d, want 1", got)
	}
}
