package terminal

import (
	"time"

	"github.com/gorilla/websocket"
	"github.com/wait/wait/database/auditlog"
)

// terminalForwardWriteTimeout 限制终端双向转发中单次 WriteMessage 的最长阻塞时间
// （review-fix S-H1）：卡住的对端不应让转发 goroutine 永久阻塞在写上。
const terminalForwardWriteTimeout = 30 * time.Second

func reportTerminalForwardError(errChan chan error, err error) {
	if err == nil {
		return
	}
	select {
	case errChan <- err:
	default:
	}
}

type terminalForwardResult struct {
	reason string
}

func terminalCloseBrowser(conn *websocket.Conn, code int, reason string) {
	if conn == nil {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
}

func terminalCloseAgent(conn *websocket.Conn, reason string) {
	if conn == nil {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason), time.Now().Add(time.Second))
}

func ForwardTerminal(id string) {
	session, exists := LoadTerminalSession(id)
	if !exists || session == nil {
		return
	}
	browser, agent := session.SnapshotConns()

	if browser == nil || agent == nil {
		return
	}
	auditlog.Log(session.RequesterIp, session.UserUUID, buildTerminalEstablishedAuditMessage(id, session.UUID), "terminal")
	establishedAt := time.Now()
	errChan := make(chan error, 1)
	resultChan := make(chan terminalForwardResult, 1)
	done := make(chan struct{})

	browser.SetReadLimit(1 << 20)
	agent.SetReadLimit(1 << 20)

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				stats := session.SnapshotStats()
				now := time.Now()
				if !stats.LastActivityAt.IsZero() && now.Sub(stats.LastActivityAt) >= terminalIdleTimeout {
					select {
					case resultChan <- terminalForwardResult{reason: "idle_timeout"}:
					default:
					}
					return
				}
				if !stats.CreatedAt.IsZero() && now.Sub(stats.CreatedAt) >= terminalMaxSessionDuration {
					select {
					case resultChan <- terminalForwardResult{reason: "max_duration_exceeded"}:
					default:
					}
					return
				}
			}
		}
	}()

	go func() {
		for {
			messageType, data, err := browser.ReadMessage()
			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}
			session.RecordBrowserActivity(len(data), time.Now())

			_ = agent.SetWriteDeadline(time.Now().Add(terminalForwardWriteTimeout))
			if messageType == websocket.TextMessage {
				if len(data) > 0 && data[0] == '{' {
					err = agent.WriteMessage(websocket.TextMessage, data)
				} else {
					err = agent.WriteMessage(websocket.BinaryMessage, data)
				}
			} else {
				err = agent.WriteMessage(websocket.BinaryMessage, data)
			}

			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}
		}
	}()

	go func() {
		for {
			_, data, err := agent.ReadMessage()
			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}
			session.RecordAgentActivity(len(data), time.Now())
			_ = browser.SetWriteDeadline(time.Now().Add(terminalForwardWriteTimeout))
			err = browser.WriteMessage(websocket.BinaryMessage, data)
			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}
		}
	}()

	disconnectReason := "connection_error"
	select {
	case result := <-resultChan:
		disconnectReason = result.reason
		switch result.reason {
		case "idle_timeout":
			terminalCloseBrowser(browser, terminalCloseCodeIdleTimeout, "terminal idle timeout")
			terminalCloseAgent(agent, "terminal idle timeout")
		case "max_duration_exceeded":
			terminalCloseBrowser(browser, terminalCloseCodeMaxDuration, "terminal max duration exceeded")
			terminalCloseAgent(agent, "terminal max duration exceeded")
		default:
			terminalCloseBrowser(browser, websocket.CloseNormalClosure, result.reason)
			terminalCloseAgent(agent, result.reason)
		}
	case <-errChan:
	}
	close(done)
	agent.Close()
	browser.Close()
	disconnectAt := time.Now()
	stats := session.SnapshotStats()
	duration := disconnectAt.Sub(establishedAt)
	if !stats.EstablishedAt.IsZero() {
		duration = disconnectAt.Sub(stats.EstablishedAt)
	}
	auditlog.Log(session.RequesterIp, session.UserUUID, buildTerminalDisconnectedAuditMessage(id, session.UUID, duration, stats, disconnectReason), "terminal")
	DeleteTerminalSession(id)
}
