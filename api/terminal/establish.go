package terminal

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/ws"
)

func EstablishConnection(c *gin.Context) {
	session_id := c.Query("id")
	clientUUIDStr := api.ClientUUIDFromContext(c)
	if api.GetRole(c) != api.RoleClient || clientUUIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"status": "error", "error": "Unauthorized"})
		return
	}
	allowed, err := terminalAccessAllowed()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "Failed to read terminal access setting"})
		return
	}
	if !allowed {
		c.JSON(http.StatusForbidden, gin.H{"status": "error", "error": "Terminal access is disabled"})
		return
	}
	session, exists := LoadTerminalSession(session_id)
	if !exists || session == nil {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "session_not_found"), "terminal")
		c.JSON(404, gin.H{"status": "error", "error": "Session not found"})
		return
	}
	if session.UUID != clientUUIDStr {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "client_mismatch"), "terminal")
		c.JSON(http.StatusForbidden, gin.H{"status": "error", "error": "Session does not belong to this client"})
		return
	}
	browser, agent := session.SnapshotConns()
	if browser == nil {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "browser_session_missing"), "terminal")
		c.JSON(404, gin.H{"status": "error", "error": "Session not found"})
		return
	}
	if agent != nil {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "already_bound"), "terminal")
		c.JSON(http.StatusConflict, gin.H{"status": "error", "error": "Session already established"})
		return
	}
	// Upgrade the connection to WebSocket
	if !websocket.IsWebSocketUpgrade(c.Request) {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "agent_upgrade_required"), "terminal")
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Require WebSocket upgrade"})
		return
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return ws.CheckAgentOrigin(r)
		},
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, "agent_upgrade_failed"), "terminal")
		if browser != nil {
			browser.Close()
		}
		DeleteTerminalSession(session_id)
		return
	}
	session, err = BindTerminalAgent(session_id, clientUUIDStr, conn)
	if err != nil {
		reason := "bind_failed"
		switch err {
		case ErrTerminalSessionNotFound:
			reason = "session_not_found"
		case ErrTerminalAgentMismatch:
			reason = "client_mismatch"
		case ErrTerminalAgentAlreadyBound:
			reason = "already_bound"
		}
		auditlog.Log(c.ClientIP(), clientUUIDStr, buildTerminalRejectedAuditMessage(clientUUIDStr, reason), "terminal")
		conn.Close()
		return
	}
	conn.SetCloseHandler(func(code int, text string) error {
		DeleteTerminalSession(session_id)
		// 通知 Browser 关闭终端连接
		browser, _ := session.SnapshotConns()
		if browser != nil {
			browser.Close()
		}
		return nil
	})
	go ForwardTerminal(session_id)
}
