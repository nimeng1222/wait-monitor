package terminal

import (
	"fmt"
	"time"
)

func buildTerminalRequestAuditMessage(id, clientUUID string) string {
	return fmt.Sprintf("request terminal: id=%s, client=%s", id, clientUUID)
}

func buildTerminalRejectedAuditMessage(clientUUID, reason string) string {
	return fmt.Sprintf("rejected terminal: client=%s, reason=%s", clientUUID, reason)
}

func buildTerminalEstablishedAuditMessage(id, clientUUID string) string {
	return fmt.Sprintf("established, terminal id:%s, client=%s", id, clientUUID)
}

func buildTerminalDisconnectedAuditMessage(id, clientUUID string, duration time.Duration, stats TerminalSessionStats, reason string) string {
	return fmt.Sprintf(
		"disconnected, terminal id:%s, client=%s, duration:%s, established_at=%s, last_activity_at=%s, browser_input_bytes=%d, agent_output_bytes=%d, reason=%s",
		id,
		clientUUID,
		duration.String(),
		stats.EstablishedAt.UTC().Format(time.RFC3339),
		stats.LastActivityAt.UTC().Format(time.RFC3339),
		stats.BrowserInputBytes,
		stats.AgentOutputBytes,
		reason,
	)
}
