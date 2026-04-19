package terminal

import (
	"time"

	"github.com/gorilla/websocket"
	"github.com/wait/wait/database/auditlog"
)

func reportTerminalForwardError(errChan chan error, err error) {
	if err == nil {
		return
	}
	select {
	case errChan <- err:
	default:
	}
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
	established_time := time.Now()
	errChan := make(chan error, 1)

	go func() {
		for {
			messageType, data, err := browser.ReadMessage()
			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}

			if messageType == websocket.TextMessage {
				if len(data) > 0 && data[0] == '{' {
					err = agent.WriteMessage(websocket.TextMessage, data)
				} else {
					err = agent.WriteMessage(websocket.BinaryMessage, data)
				}
			} else {
				// 二进制消息，原样传递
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
			err = browser.WriteMessage(websocket.BinaryMessage, data)
			if err != nil {
				reportTerminalForwardError(errChan, err)
				return
			}
		}
	}()

	// 等待错误或主动关闭
	<-errChan
	// 关闭连接
	agent.Close()
	browser.Close()
	disconnect_time := time.Now()
	auditlog.Log(session.RequesterIp, session.UserUUID, buildTerminalDisconnectedAuditMessage(id, session.UUID, disconnect_time.Sub(established_time)), "terminal")
	DeleteTerminalSession(id)
}
