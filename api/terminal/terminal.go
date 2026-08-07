package terminal

import (
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	terminalAgentConnectTimeout = 30 * time.Second
	terminalIdleTimeout         = 5 * time.Minute
	terminalMaxSessionDuration  = 30 * time.Minute
	terminalMaxSessionsGlobal   = 32
	terminalMaxSessionsPerUser  = 4

	terminalCloseCodeConnectTimeout = 4000
	terminalCloseCodeIdleTimeout    = 4008
	terminalCloseCodeMaxDuration    = 4009
	terminalCloseCodeSessionLimit   = 4010
)

type TerminalSession struct {
	mu                sync.RWMutex
	UUID              string
	UserUUID          string
	Browser           *websocket.Conn
	Agent             *websocket.Conn
	RequesterIp       string
	CreatedAt         time.Time
	EstablishedAt     time.Time
	LastActivityAt    time.Time
	BrowserInputBytes int64
	AgentOutputBytes  int64
	revokeReleases    []func()
}

type TerminalSessionStats struct {
	CreatedAt         time.Time
	EstablishedAt     time.Time
	LastActivityAt    time.Time
	BrowserInputBytes int64
	AgentOutputBytes  int64
}

var (
	ErrTerminalSessionNotFound    = errors.New("terminal session not found")
	ErrTerminalAgentMismatch      = errors.New("terminal session does not belong to this client")
	ErrTerminalAgentAlreadyBound  = errors.New("terminal session already has an agent")
	ErrTerminalClientSessionLimit = errors.New("terminal session limit reached for this client")
	ErrTerminalUserSessionLimit   = errors.New("terminal session limit reached for this user")
	ErrTerminalGlobalSessionLimit = errors.New("terminal global session limit reached")
)

func (s *TerminalSession) SnapshotConns() (*websocket.Conn, *websocket.Conn) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Browser, s.Agent
}

func (s *TerminalSession) AddRevocationRelease(release func()) {
	if release == nil {
		return
	}
	s.mu.Lock()
	s.revokeReleases = append(s.revokeReleases, release)
	s.mu.Unlock()
}

func (s *TerminalSession) releaseRevocations() {
	s.mu.Lock()
	releases := s.revokeReleases
	s.revokeReleases = nil
	s.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

func (s *TerminalSession) CloseConnections() {
	browser, agent := s.SnapshotConns()
	if agent != nil {
		_ = agent.Close()
	}
	if browser != nil {
		_ = browser.Close()
	}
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
	now := time.Now()
	if s.EstablishedAt.IsZero() {
		s.EstablishedAt = now
	}
	s.LastActivityAt = now
}

func (s *TerminalSession) TrySetAgent(conn *websocket.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Agent != nil {
		return false
	}
	s.Agent = conn
	now := time.Now()
	if s.EstablishedAt.IsZero() {
		s.EstablishedAt = now
	}
	s.LastActivityAt = now
	return true
}

func (s *TerminalSession) RecordBrowserActivity(size int, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	s.LastActivityAt = at
	if size > 0 {
		s.BrowserInputBytes += int64(size)
	}
}

func (s *TerminalSession) RecordAgentActivity(size int, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	s.LastActivityAt = at
	if size > 0 {
		s.AgentOutputBytes += int64(size)
	}
}

func (s *TerminalSession) SnapshotStats() TerminalSessionStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return TerminalSessionStats{
		CreatedAt:         s.CreatedAt,
		EstablishedAt:     s.EstablishedAt,
		LastActivityAt:    s.LastActivityAt,
		BrowserInputBytes: s.BrowserInputBytes,
		AgentOutputBytes:  s.AgentOutputBytes,
	}
}

var (
	TerminalSessionsMutex = &sync.RWMutex{}
	TerminalSessions      = make(map[string]*TerminalSession)
)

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

func CreateTerminalSession(id string, session *TerminalSession) error {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	if len(TerminalSessions) >= terminalMaxSessionsGlobal {
		return ErrTerminalGlobalSessionLimit
	}
	userSessions := 0
	for _, existing := range TerminalSessions {
		if existing == nil {
			continue
		}
		if existing.UUID == session.UUID {
			return ErrTerminalClientSessionLimit
		}
		if session.UserUUID != "" && existing.UserUUID == session.UserUUID {
			userSessions++
		}
	}
	if session.UserUUID != "" && userSessions >= terminalMaxSessionsPerUser {
		return ErrTerminalUserSessionLimit
	}
	TerminalSessions[id] = session
	return nil
}

func DeleteTerminalSession(id string) {
	TerminalSessionsMutex.Lock()
	session := TerminalSessions[id]
	delete(TerminalSessions, id)
	TerminalSessionsMutex.Unlock()
	if session != nil {
		session.releaseRevocations()
	}
}

func HasActiveTerminalSessionForClient(clientUUID string) bool {
	TerminalSessionsMutex.RLock()
	defer TerminalSessionsMutex.RUnlock()
	for _, session := range TerminalSessions {
		if session != nil && session.UUID == clientUUID {
			return true
		}
	}
	return false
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
