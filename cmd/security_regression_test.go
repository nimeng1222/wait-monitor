package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/ws"
)

// Run in a helper process to isolate the real route stack, singleton database,
// auth caches and background log writer from the other cmd tests. Every record
// and credential is synthetic. review-2026-10-24 S01/S02
func TestSecurityRegression20261024(t *testing.T) {
	if os.Getenv("WAIT_SECURITY_REGRESSION_CHILD") != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(binary, "-test.run=^TestSecurityRegression20261024$", "-test.v")
		child.Env = append(os.Environ(), "WAIT_SECURITY_REGRESSION_CHILD=1", "WAIT_DB_FILE="+t.TempDir()+"/security.db")
		out, err := child.CombinedOutput()
		t.Log(string(out))
		if err != nil {
			t.Fatalf("isolated security regression failed: %v", err)
		}
		return
	}
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	defer auditlog.Close()
	if err := config.SetMany(map[string]any{config.PrivateSiteKey: true, config.GeoIpEnabledKey: false}); err != nil {
		t.Fatal(err)
	}
	a, tokenA, err := clients.CreateClientWithName("security-agent-a")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := clients.CreateClientWithName("security-agent-b")
	if err != nil {
		t.Fatal(err)
	}
	hidden, _, err := clients.CreateClientWithName("security-hidden")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Client{}).Where("uuid = ?", b).Updates(map[string]any{"cpu_name": "SYNTHETIC-CPU", "kernel_version": "SYNTHETIC-KERNEL", "ipv4": "192.0.2.42", "remark": "PRIVATE-NOTE"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Client{}).Where("uuid = ?", hidden).Update("hidden", true).Error; err != nil {
		t.Fatal(err)
	}
	clients.InvalidateClientCache()
	api.Records.Set(b, []common.Report{{CPU: common.CPUReport{Usage: 37}, UpdatedAt: time.Now()}}, -1)
	defer api.Records.Delete(b)
	ws.SetLatestReport(b, &common.Report{CPU: common.CPUReport{Usage: 37}, UpdatedAt: time.Now()})
	defer ws.DeleteLatestReport(b)

	newRouter := func(barrier gin.HandlerFunc) *gin.Engine {
		r := gin.New()
		_ = r.SetTrustedProxies(nil)
		r.Use(api.IdentityMiddleware())
		if barrier != nil {
			r.Use(barrier)
		}
		r.Use(api.PrivateSiteMiddleware(), SecurityHeadersMiddleware())
		RegisterRoutes(r)
		return r
	}
	router := newRouter(nil)
	request := func(method, path, auth string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	assertClosed := func(t *testing.T, conn *websocket.Conn) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, payload, err := conn.ReadMessage()
		if err == nil {
			t.Fatalf("revoked connection returned data: %s", payload)
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("unauthorized connection stayed open until timeout")
		}
	}

	t.Run("private_site_agent_scope", func(t *testing.T) {
		for _, auth := range []string{"", "Token " + tokenA} {
			for _, path := range []string{"/api/nodes", "/api/recent/" + b, "/api/records/load?uuid=" + b, "/api/clients", "/api/rpc2", "/api/mjpeg_live", "/api/admin/client/list"} {
				if w := request("GET", path, auth, nil); w.Code != 401 {
					t.Errorf("%s returned %d", path, w.Code)
				}
			}
			body := []byte(`{"jsonrpc":"2.0","id":1,"method":"common:getNodes"}`)
			if w := request("POST", "/api/rpc2", auth, body); w.Code != 401 {
				t.Errorf("RPC returned %d", w.Code)
			}
		}
		if w := request("GET", "/api/clients/report-features", "Token "+tokenA, nil); w.Code != 200 {
			t.Fatalf("private mode broke Agent interface: %d", w.Code)
		}
	})
	t.Run("public_machine_metrics_preserved", func(t *testing.T) {
		if err := config.Set(config.PrivateSiteKey, false); err != nil {
			t.Fatal(err)
		}
		defer config.Set(config.PrivateSiteKey, true)
		for _, auth := range []string{"", "Token " + tokenA} {
			w := request("GET", "/api/nodes", auth, nil)
			if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("SYNTHETIC-CPU")) || !bytes.Contains(w.Body.Bytes(), []byte("SYNTHETIC-KERNEL")) {
				t.Fatalf("public inventory changed: %d %s", w.Code, w.Body.String())
			}
			for _, secret := range []string{"192.0.2.42", "PRIVATE-NOTE", hidden} {
				if bytes.Contains(w.Body.Bytes(), []byte(secret)) {
					t.Fatal("public inventory leaked private field")
				}
			}
			if w := request("GET", "/api/recent/"+b, auth, nil); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("37")) {
				t.Fatalf("public telemetry changed: %d", w.Code)
			}
		}
	})
	for _, mode := range []string{"agent", "api_key"} {
		for _, path := range []string{"/api/clients", "/api/rpc2"} {
			t.Run("rotation_before_registration_"+mode+path, func(t *testing.T) {
				// Agent dashboard access is public-only after S01. Test its
				// revocation race in public mode rather than failing at that gate.
				if err := config.Set(config.PrivateSiteKey, mode == "api_key"); err != nil {
					t.Fatal(err)
				}
				defer config.Set(config.PrivateSiteKey, true)
				token, err := clients.ResetClientToken(a)
				if err != nil {
					t.Fatal(err)
				}
				auth := "Token " + token
				if mode == "api_key" {
					if err := config.StoreAPIKey("synthetic-before-rotation"); err != nil {
						t.Fatal(err)
					}
					auth = "Bearer synthetic-before-rotation"
				}
				arrived, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				srv := httptest.NewServer(newRouter(func(c *gin.Context) {
					if c.Request.URL.Path == path {
						once.Do(func() { close(arrived); <-resume })
					}
					c.Next()
				}))
				defer srv.Close()
				type dialResult struct {
					conn *websocket.Conn
					err  error
				}
				result := make(chan dialResult, 1)
				go func() {
					conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, http.Header{"Authorization": []string{auth}, "Origin": []string{srv.URL}})
					result <- dialResult{conn, err}
				}()
				select {
				case <-arrived:
				case <-time.After(3 * time.Second):
					close(resume)
					t.Fatal("authentication barrier not reached")
				}
				if mode == "agent" {
					if _, err := clients.ResetClientToken(a); err != nil {
						close(resume)
						t.Fatal(err)
					}
					connectionregistry.RevokeAgent(a)
				} else {
					if err := config.StoreAPIKey("synthetic-after-rotation"); err != nil {
						close(resume)
						t.Fatal(err)
					}
					connectionregistry.RevokeAPIKeyAdmins()
				}
				close(resume)
				got := <-result
				if got.err != nil {
					return
				} // Rejecting before upgrade is safe too.
				defer got.conn.Close()
				if path == "/api/rpc2" {
					_ = got.conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "common:getNodes"})
				} else {
					_ = got.conn.WriteMessage(websocket.TextMessage, []byte("get"))
				}
				assertClosed(t, got.conn)
			})
		}
	}
	t.Run("public_agent_stream_closes_when_site_becomes_private", func(t *testing.T) {
		config.Set(config.PrivateSiteKey, false)
		defer config.Set(config.PrivateSiteKey, true)
		token, err := clients.ResetClientToken(a)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(newRouter(nil))
		defer srv.Close()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/api/clients", http.Header{"Authorization": []string{"Token " + token}, "Origin": []string{srv.URL}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("get"))
		var snapshot json.RawMessage
		if err := conn.ReadJSON(&snapshot); err != nil {
			t.Fatal(err)
		}
		if err := config.Set(config.PrivateSiteKey, true); err != nil {
			t.Fatal(err)
		}
		assertClosed(t, conn)
	})
}
