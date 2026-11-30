package notification

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func setupChannelRouteTest(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if flags.DatabaseFile == "" {
		flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	}
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM notification_routes")
	})
}

func channelRequest(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	// 路由模式固定用 :source 参数，请求路径是具体 source。
	pattern := "/api/admin/notification/channels"
	if method == http.MethodPut || method == http.MethodDelete {
		pattern += "/:source"
	}
	router := gin.New()
	router.Handle(method, pattern, func(c *gin.Context) {
		switch method {
		case http.MethodGet:
			GetNotificationChannels(c)
		case http.MethodPut:
			SetNotificationChannel(c)
		case http.MethodDelete:
			DeleteNotificationChannel(c)
		}
	})
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestSetNotificationChannelRejectsInvalidInput(t *testing.T) {
	setupChannelRouteTest(t)
	cases := []struct {
		name   string
		source string
		body   notificationRouteInput
	}{
		{"unknown provider", "offline", notificationRouteInput{Providers: []string{"no-such-provider"}}},
		{"duplicate provider", "offline", notificationRouteInput{Providers: []string{"telegram", "telegram"}}},
		{"empty provider", "offline", notificationRouteInput{Providers: []string{"empty"}}},
		{"escalation without minutes", "offline", notificationRouteInput{
			Providers: []string{"telegram"}, EscalationProviders: []string{"email"},
		}},
		{"unknown source", "not-a-source", notificationRouteInput{Providers: []string{"telegram"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/"+tc.source, tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
			}
		})
	}
}

// New disabled routes must stay disabled, including rule overrides; omission
// still defaults to enabled and updates retain explicit false. R06.
func TestNotificationRouteEnabledCreationAndUpdates(t *testing.T) {
	setupChannelRouteTest(t)
	cases := []struct {
		name, source, rule string
		enabled            *bool
		want               bool
	}{
		{name: "disabled source", source: "offline", enabled: boolPointer(false), want: false},
		{name: "disabled rule", source: "load", rule: "42", enabled: boolPointer(false), want: false},
		{name: "omitted defaults enabled", source: "traffic", want: true},
		{name: "enabled source", source: "expire", enabled: boolPointer(true), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/"+tc.source, notificationRouteInput{RuleID: tc.rule, Enabled: tc.enabled, Providers: []string{"telegram"}})
			if w.Code != http.StatusOK {
				t.Fatalf("create: %d %s", w.Code, w.Body.String())
			}
			var response struct {
				Data models.NotificationRoute `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			var stored models.NotificationRoute
			if err := dbcore.GetDBInstance().Where("source = ? AND rule_id = ?", tc.source, tc.rule).First(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if response.Data.Enabled != tc.want || stored.Enabled != tc.want {
				t.Fatalf("enabled: response=%v stored=%v want=%v", response.Data.Enabled, stored.Enabled, tc.want)
			}
			w = channelRequest(t, http.MethodPut, "/api/admin/notification/channels/"+tc.source, notificationRouteInput{RuleID: tc.rule, Enabled: boolPointer(false)})
			if w.Code != http.StatusOK {
				t.Fatalf("update: %d %s", w.Code, w.Body.String())
			}
			if err := dbcore.GetDBInstance().First(&stored, stored.Id).Error; err != nil {
				t.Fatal(err)
			}
			if stored.Enabled {
				t.Fatal("update enabled a disabled route")
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func TestSetNotificationChannelPersistsOrderedRoute(t *testing.T) {
	setupChannelRouteTest(t)
	enabled := true
	minutes := 20
	cooldown := 600
	w := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/offline", notificationRouteInput{
		Enabled:             &enabled,
		Providers:           []string{"telegram", "email"},
		EscalationProviders: []string{"webhook"},
		EscalationMinutes:   &minutes,
		CooldownSeconds:     &cooldown,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	route, err := database.GetNotificationRouteBySource("offline")
	if err != nil {
		t.Fatalf("read stored route: %v", err)
	}
	if !route.Enabled {
		t.Fatal("route was stored disabled")
	}
	if len(route.Providers) != 2 || route.Providers[0] != "telegram" || route.Providers[1] != "email" {
		t.Fatalf("stored provider order = %v", route.Providers)
	}
	if len(route.EscalationProviders) != 1 || route.EscalationProviders[0] != "webhook" {
		t.Fatalf("stored escalation providers = %v", route.EscalationProviders)
	}
	if route.EscalationMinutes != 20 || route.CooldownSeconds != 600 {
		t.Fatalf("stored escalation window = %d cooldown = %d", route.EscalationMinutes, route.CooldownSeconds)
	}
}

// 规则覆盖 API：load 具体规则可以拥有独立于来源默认链的渠道链。
func TestSetNotificationChannelRuleOverride(t *testing.T) {
	setupChannelRouteTest(t)
	minutes := 15
	rule := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/load", notificationRouteInput{
		RuleID:            "7",
		Providers:         []string{"email", "webhook"},
		EscalationMinutes: &minutes,
	})
	if rule.Code != http.StatusOK {
		t.Fatalf("rule override status = %d: %s", rule.Code, rule.Body.String())
	}
	stored, err := database.GetNotificationRouteByRule("load", "7")
	if err != nil {
		t.Fatalf("read rule route: %v", err)
	}
	if len(stored.Providers) != 2 || stored.Providers[0] != "email" {
		t.Fatalf("rule providers = %v", stored.Providers)
	}

	// 非数字 rule_id 拒绝。
	bad := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/load", notificationRouteInput{
		RuleID: "abc", Providers: []string{"email"},
	})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("non-numeric rule_id status = %d, want 400: %s", bad.Code, bad.Body.String())
	}

	// 规则覆盖与来源默认链可以共存。
	source := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/load", notificationRouteInput{
		Providers: []string{"telegram"},
	})
	if source.Code != http.StatusOK {
		t.Fatalf("source route status = %d: %s", source.Code, source.Body.String())
	}
	routes := database.ListNotificationRoutes()
	if len(routes) != 2 {
		t.Fatalf("routes = %d, want 2 (source default + rule override)", len(routes))
	}
}

func TestGetNotificationChannelsListsSourcesAndProviders(t *testing.T) {
	setupChannelRouteTest(t)
	w := channelRequest(t, http.MethodGet, "/api/admin/notification/channels", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			Sources   []string `json:"sources"`
			Routes    []map[string]any
			Providers []struct {
				Name       string `json:"name"`
				Configured bool   `json:"configured"`
				HasSecrets bool   `json:"has_secrets"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload %q: %v", w.Body.String(), err)
	}
	if len(payload.Data.Sources) == 0 {
		t.Fatal("sources enumeration missing")
	}
	if len(payload.Data.Providers) == 0 {
		t.Fatal("provider inventory missing")
	}
	names := map[string]bool{}
	for _, provider := range payload.Data.Providers {
		names[provider.Name] = true
	}
	if !names["telegram"] || !names["email"] {
		t.Fatalf("provider inventory missing known channels: %v", names)
	}
}

func TestDeleteNotificationChannelReturnsToLegacy(t *testing.T) {
	setupChannelRouteTest(t)
	w := channelRequest(t, http.MethodPut, "/api/admin/notification/channels/load", notificationRouteInput{
		Providers: []string{"telegram"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create status = %d: %s", w.Code, w.Body.String())
	}
	w = channelRequest(t, http.MethodDelete, "/api/admin/notification/channels/load", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", w.Code, w.Body.String())
	}
	if _, err := database.GetNotificationRouteBySource("load"); err == nil {
		t.Fatal("route still present after delete")
	}
}
