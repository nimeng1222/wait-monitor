package terminal

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/utils"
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
	// 建立ws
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
		return
	}
	// 新建一个终端连接
	id := utils.GenerateRandomString(32)
	session := &TerminalSession{
		UserUUID:    userUUID,
		UUID:        uuid,
		Browser:     conn,
		Agent:       nil,
		RequesterIp: c.ClientIP(),
	}

	StoreTerminalSession(id, session)
	auditlog.Log(c.ClientIP(), userUUID, buildTerminalRequestAuditMessage(id, session.UUID), "terminal")
	conn.SetCloseHandler(func(code int, text string) error {
		logutil.Info("TERMINAL", "browser terminal connection closed",
			slog.String("terminal_id", id),
			slog.String("client_uuid", session.UUID),
			slog.Int("close_code", code),
			slog.String("close_text", text),
		)
		DeleteTerminalSession(id)
		// 通知 Agent 关闭终端连接
		if agent := session.AgentConn(); agent != nil {
			agent.Close()
		}
		return nil
	})

	clientConn := ws.GetConnectedClients()[uuid]
	if clientConn == nil {
		conn.WriteMessage(1, []byte("Client offline!\n被控端离线!\n"))
		conn.Close()
		DeleteTerminalSession(id)
		return
	}
	err = clientConn.WriteJSON(gin.H{
		"message":    "terminal",
		"request_id": id,
	})
	if err != nil {
		conn.Close()
		DeleteTerminalSession(id)
		return
	}
	conn.WriteMessage(1, []byte("等待被控端连接 waiting for agent...\n"))
	// 如果没有连接上，则关闭连接
	time.AfterFunc(30*time.Second, func() {
		current, exists := LoadTerminalSession(id)
		if !exists || current != session || session.AgentConn() != nil {
			return
		}

		DeleteTerminalSession(id)

		browser, _ := session.SnapshotConns()
		if browser != nil {
			browser.WriteMessage(1, []byte("被控端连接超时 timeout\n"))
			browser.Close()
		}
		conn.Close()
	})
}
