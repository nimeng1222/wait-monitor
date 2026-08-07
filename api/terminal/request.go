package terminal

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/connectionregistry"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/ws"
)

var getAllowCors = func() bool {
	v, _ := config.GetAs[bool](config.AllowCorsKey, false)
	return v
}

var terminalAccessAllowed = func() (bool, error) {
	return config.GetAs[bool](config.AllowTerminalAccessKey, false)
}

// terminalWriteDeadline 是浏览器侧 WS 写超时（review-2026-07-21 N6）。
// 初始握手后的窗口提示消息若卡在对端，会阻塞 session 创建流程。
const terminalWriteDeadline = 10 * time.Second

// safeWriteMessage 带写超时的 WriteMessage，写失败仅记日志不返回错误
// （这些是初始化阶段的提示消息，失败不应中断主流程）。
func safeWriteMessage(conn *websocket.Conn, messageType int, data []byte) {
	if conn == nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(terminalWriteDeadline))
	if err := conn.WriteMessage(messageType, data); err != nil {
		logutil.Warn("TERMINAL", "write message failed",
			slog.String("error", err.Error()),
		)
	}
}

func RequestTerminal(c *gin.Context) {
	allowed, err := terminalAccessAllowed()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Failed to read terminal access setting"})
		return
	}
	if !allowed {
		c.JSON(http.StatusForbidden, gin.H{"status": "error", "message": "Terminal access is disabled"})
		return
	}

	uuid := c.Param("uuid")
	userUUIDValue, exists := c.Get("uuid")
	userUUID, ok := userUUIDValue.(string)
	if !exists || !ok || strings.TrimSpace(userUUID) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"status": "error", "message": "Unauthorized"})
		return
	}
	_, err = clients.GetClientByUUID(uuid)
	if err != nil {
		c.JSON(400, gin.H{
			"status":  "error",
			"message": "Client not found",
		})
		return
	}
	if HasActiveTerminalSessionForClient(uuid) {
		auditlog.Log(c.ClientIP(), userUUID, buildTerminalRejectedAuditMessage(uuid, "client_session_limit_reached"), "terminal")
		c.JSON(http.StatusConflict, gin.H{"status": "error", "message": "Terminal session already active for this client"})
		return
	}
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "Require WebSocket upgrade"})
		return
	}
	allowCors := getAllowCors()
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return ws.CheckOriginWithCORS(r, allowCors)
		},
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		auditlog.Log(c.ClientIP(), userUUID, buildTerminalRejectedAuditMessage(uuid, "browser_upgrade_failed"), "terminal")
		return
	}
	id := utils.GenerateRandomString(32)
	now := time.Now()
	session := &TerminalSession{
		UserUUID:       userUUID,
		UUID:           uuid,
		Browser:        conn,
		Agent:          nil,
		RequesterIp:    c.ClientIP(),
		CreatedAt:      now,
		LastActivityAt: now,
	}

	if err := CreateTerminalSession(id, session); err != nil {
		reason := "session_limit_reached"
		switch err {
		case ErrTerminalClientSessionLimit:
			reason = "client_session_limit_reached"
		case ErrTerminalUserSessionLimit:
			reason = "user_session_limit_reached"
		case ErrTerminalGlobalSessionLimit:
			reason = "global_session_limit_reached"
		}
		auditlog.Log(c.ClientIP(), userUUID, buildTerminalRejectedAuditMessage(uuid, reason), "terminal")
		safeWriteMessage(conn, websocket.TextMessage, []byte("Terminal session limit reached\n"))
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(terminalCloseCodeSessionLimit, reason), time.Now().Add(time.Second))
		conn.Close()
		return
	}
	revokeTerminal := func() {
		DeleteTerminalSession(id)
		session.CloseConnections()
	}
	if api.IsAPIKeyRequest(c) {
		session.AddRevocationRelease(connectionregistry.RegisterAPIKeyAdmin(revokeTerminal))
	} else {
		sessionID := accounts.SessionPublicID(api.ContextString(c, "session"))
		session.AddRevocationRelease(connectionregistry.RegisterAdmin(sessionID, userUUID, revokeTerminal))
	}
	session.AddRevocationRelease(connectionregistry.RegisterAgent(uuid, revokeTerminal))
	auditlog.Log(c.ClientIP(), userUUID, buildTerminalRequestAuditMessage(id, session.UUID), "terminal")
	conn.SetCloseHandler(func(code int, text string) error {
		logutil.Info("TERMINAL", "browser terminal connection closed",
			slog.String("terminal_id", id),
			slog.String("client_uuid", session.UUID),
			slog.Int("close_code", code),
			slog.String("close_text", text),
		)
		DeleteTerminalSession(id)
		if agent := session.AgentConn(); agent != nil {
			agent.Close()
		}
		return nil
	})

	clientConn, _ := ws.GetConnectedClient(uuid)
	if clientConn == nil {
		auditlog.Log(c.ClientIP(), userUUID, buildTerminalRejectedAuditMessage(uuid, "client_offline"), "terminal")
		safeWriteMessage(conn, websocket.TextMessage, []byte("Client offline!\n被控端离线!\n"))
		conn.Close()
		DeleteTerminalSession(id)
		return
	}
	err = clientConn.WriteJSON(gin.H{
		"message":    "terminal",
		"request_id": id,
	})
	if err != nil {
		auditlog.Log(c.ClientIP(), userUUID, buildTerminalRejectedAuditMessage(uuid, "notify_agent_failed"), "terminal")
		conn.Close()
		DeleteTerminalSession(id)
		return
	}
	safeWriteMessage(conn, 1, []byte("等待被控端连接 waiting for agent...\n"))
	time.AfterFunc(terminalAgentConnectTimeout, func() {
		current, exists := LoadTerminalSession(id)
		if !exists || current != session || session.AgentConn() != nil {
			return
		}

		DeleteTerminalSession(id)
		auditlog.Log(session.RequesterIp, session.UserUUID, buildTerminalRejectedAuditMessage(session.UUID, "agent_connect_timeout"), "terminal")

		browser, _ := session.SnapshotConns()
		if browser != nil {
			browser.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(terminalCloseCodeConnectTimeout, "agent connect timeout"), time.Now().Add(time.Second))
			safeWriteMessage(browser, 1, []byte("被控端连接超时 timeout\n"))
			browser.Close()
		}
		conn.Close()
	})
}
