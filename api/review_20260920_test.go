package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/ws"
)

func TestReviewGuestSocketClosedWhenSiteBecomesPrivate(t *testing.T) {
	_ = dbcore.GetDBInstance()
	if err := config.Set(config.PrivateSiteKey, false); err != nil {
		t.Fatal(err)
	}
	defer config.Set(config.PrivateSiteKey, false)
	router := gin.New()
	router.Use(IdentityMiddleware(), PrivateSiteMiddleware())
	router.GET("/api/clients", GetClients)
	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/clients", http.Header{"Origin": []string{server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer ws.DeleteLatestReport("review-visible-node")
	ws.SetLatestReport("review-visible-node", &common.Report{CPU: common.CPUReport{Usage: 42}})
	if err := config.Set(config.PrivateSiteKey, true); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte("get")); err != nil {
		return
	}
	_, payload, err := conn.ReadMessage()
	if err == nil {
		t.Errorf("existing guest socket still receives telemetry after private_site=true: %s", payload)
	}
}
