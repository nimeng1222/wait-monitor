package terminal

import (
	"errors"
	"sync"

	"github.com/gorilla/websocket"
)

type TerminalSession struct {
	mu          sync.RWMutex
	UUID        string
	UserUUID    string
	Browser     *websocket.Conn
	Agent       *websocket.Conn
	RequesterIp string
}

var (
	ErrTerminalSessionNotFound   = errors.New("terminal session not found")
	ErrTerminalAgentMismatch     = errors.New("terminal session does not belong to this client")
	ErrTerminalAgentAlreadyBound = errors.New("terminal session already has an agent")
)

func (s *TerminalSession) SnapshotConns() (*websocket.Conn, *websocket.Conn) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Browser, s.Agent
}

func (s *TerminalSession) AgentConn() *websocket.Conn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Agent
}

func (s *TerminalSession) SetAgent(conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Agent = conn
}

func (s *TerminalSession) TrySetAgent(conn *websocket.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Agent != nil {
		return false
	}
	s.Agent = conn
	return true
}

var TerminalSessionsMutex = &sync.RWMutex{}
var TerminalSessions = make(map[string]*TerminalSession)

func LoadTerminalSession(id string) (*TerminalSession, bool) {
	TerminalSessionsMutex.RLock()
	defer TerminalSessionsMutex.RUnlock()
	session, exists := TerminalSessions[id]
	return session, exists
}

func StoreTerminalSession(id string, session *TerminalSession) {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	TerminalSessions[id] = session
}

func DeleteTerminalSession(id string) {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	delete(TerminalSessions, id)
}

func BindTerminalAgent(id string, clientUUID string, conn *websocket.Conn) (*TerminalSession, error) {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()

	session, exists := TerminalSessions[id]
	if !exists || session == nil {
		return nil, ErrTerminalSessionNotFound
	}
	if session.UUID != clientUUID {
		return nil, ErrTerminalAgentMismatch
	}
	if !session.TrySetAgent(conn) {
		return nil, ErrTerminalAgentAlreadyBound
	}

	return session, nil
}
