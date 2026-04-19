package terminal

import (
	"fmt"
	"time"
)

func buildTerminalRequestAuditMessage(id, clientUUID string) string {
	return fmt.Sprintf("request terminal: id=%s, client=%s", id, clientUUID)
}

func buildTerminalEstablishedAuditMessage(id, clientUUID string) string {
	return fmt.Sprintf("established, terminal id:%s, client=%s", id, clientUUID)
}

func buildTerminalDisconnectedAuditMessage(id, clientUUID string, duration time.Duration) string {
	return fmt.Sprintf("disconnected, terminal id:%s, client=%s, duration:%s", id, clientUUID, duration.String())
}
