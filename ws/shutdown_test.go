package ws

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCloseAllGoingAwayNotifiesAgentsAndViewers(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	registered := make(chan struct{}, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		sc := NewSafeConn(conn)
		if r.URL.Path == "/agent" {
			SetConnectedClients("shutdown-agent-1", sc)
			registered <- struct{}{}
			for {
				if _, _, err := sc.ReadMessage(); err != nil {
					DeleteClientConditionally("shutdown-agent-1", sc)
					return
				}
			}
		}
		unreg := RegisterActiveWS(func() { SendGoingAway(sc) })
		defer unreg()
		registered <- struct{}{}
		for {
			if _, _, err := sc.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	agentConn, _, err := websocket.DefaultDialer.Dial(wsURL+"/agent", nil)
	if err != nil {
		t.Fatalf("dial agent: %v", err)
	}
	defer agentConn.Close()

	viewerConn, _, err := websocket.DefaultDialer.Dial(wsURL+"/viewer", nil)
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}
	defer viewerConn.Close()

	<-registered
	<-registered

	var callbackCalled atomic.Int32
	unreg := RegisterActiveWS(func() { callbackCalled.Add(1) })
	defer unreg()

	CloseAllGoingAway()

	if callbackCalled.Load() != 1 {
		t.Fatalf("expected custom active WS closer to run once, got %d", callbackCalled.Load())
	}

	for name, c := range map[string]*websocket.Conn{"agent": agentConn, "viewer": viewerConn} {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err := c.ReadMessage()
		if !websocket.IsCloseError(err, websocket.CloseGoingAway) {
			t.Fatalf("%s expected CloseGoingAway (1001), got err=%v", name, err)
		}
	}
}
