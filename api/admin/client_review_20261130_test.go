package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// review-2026-11-30: AddClient, EditClient, and ClearRecord must check
// RequesterUUIDFromContext BEFORE mutating the database.
func TestAdminClientMutationsRejectUnauthorizedBeforeDBWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()

	existingUUID, _, err := clients.CreateClientWithName("pre-auth-original")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clients.DeleteClient(existingUUID) })
	if err := db.Create(&models.Record{Client: existingUUID, Time: models.Now(), Cpu: 33}).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.POST("/add", AddClient)
	r.POST("/edit/:uuid", EditClient)
	r.POST("/clear", ClearRecord)

	// 1. AddClient without uuid in context -> 401 and no client created.
	var countBefore int64
	db.Model(&models.Client{}).Count(&countBefore)
	body, _ := json.Marshal(map[string]string{"name": "should-not-exist"})
	req, _ := http.NewRequest(http.MethodPost, "/add", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("AddClient without uuid: got %d, want 401", w.Code)
	}
	var countAfter int64
	db.Model(&models.Client{}).Count(&countAfter)
	if countAfter != countBefore {
		t.Fatalf("AddClient mutated DB despite 401: before=%d after=%d", countBefore, countAfter)
	}

	// 2. EditClient without uuid in context -> 401 and client name unchanged.
	editBody, _ := json.Marshal(map[string]any{"name": "hacked-name"})
	req2, _ := http.NewRequest(http.MethodPost, "/edit/"+existingUUID, bytes.NewReader(editBody))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("EditClient without uuid: got %d, want 401", w2.Code)
	}
	gotClient, err := clients.GetClientByUUID(existingUUID)
	if err != nil {
		t.Fatal(err)
	}
	if gotClient.Name != "pre-auth-original" {
		t.Fatalf("EditClient mutated DB despite 401: name=%q", gotClient.Name)
	}

	// 3. ClearRecord without uuid in context -> 401 and records preserved.
	req3, _ := http.NewRequest(http.MethodPost, "/clear", nil)
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusUnauthorized {
		t.Fatalf("ClearRecord without uuid: got %d, want 401", w3.Code)
	}
	var recCount int64
	db.Model(&models.Record{}).Where("client = ?", existingUUID).Count(&recCount)
	if recCount == 0 {
		t.Fatal("ClearRecord deleted records despite 401")
	}
}

// review-2026-11-30 P2-6: RemoveClient clears in-memory api.Records and adjusts
// api.RecordsSampleCount cleanly.
func TestRemoveClientClearsCachedReportsAndSampleCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	clientUUID, _, err := clients.CreateClientWithName("remove-mem-cleanup")
	if err != nil {
		t.Fatal(err)
	}

	api.RecordsRMWMu.Lock()
	api.Records.Set(clientUUID, []common.Report{{UUID: clientUUID, UpdatedAt: time.Now()}, {UUID: clientUUID, UpdatedAt: time.Now()}}, cache.NoExpiration)
	api.RecordsSampleCount += 2
	beforeSamples := api.RecordsSampleCount
	api.RecordsRMWMu.Unlock()

	r := gin.New()
	r.POST("/remove/:uuid", func(c *gin.Context) {
		c.Set("uuid", "admin-test-uuid")
		RemoveClient(c)
	})
	req, _ := http.NewRequest(http.MethodPost, "/remove/"+clientUUID, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("RemoveClient: got %d (%s)", w.Code, w.Body.String())
	}

	api.RecordsRMWMu.Lock()
	_, stillCached := api.Records.Get(clientUUID)
	afterSamples := api.RecordsSampleCount
	api.RecordsRMWMu.Unlock()

	if stillCached {
		t.Fatal("expected RemoveClient to delete client entry from api.Records")
	}
	if afterSamples != beforeSamples-2 {
		t.Fatalf("expected RecordsSampleCount decremented by 2: before=%d after=%d", beforeSamples, afterSamples)
	}
}

// review-2026-12-10: AddClient rejects malformed JSON and invalid names with 400,
// EditClient returns 400 on validation errors (not 500), and parseClientListPage caps page.
func TestAdminClientInputValidationAndPageCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	existingUUID, _, err := clients.CreateClientWithName("edit-validation-target")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clients.DeleteClient(existingUUID) })

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("uuid", "admin-validator"); c.Next() })
	r.POST("/add", AddClient)
	r.POST("/edit/:uuid", EditClient)

	// 1. Malformed JSON on AddClient -> 400 (must not silently create client).
	wBadJSON := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/add", bytes.NewBufferString("{bad-json"))
	reqBad.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wBadJSON, reqBad)
	if wBadJSON.Code != http.StatusBadRequest {
		t.Fatalf("malformed AddClient JSON: got %d want 400", wBadJSON.Code)
	}

	// 2. Control char or >128 runes name on AddClient -> 400.
	for _, badName := range []string{"bad\nname", strings.Repeat("a", 129)} {
		b, _ := json.Marshal(map[string]string{"name": badName})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/add", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("AddClient bad name %q: got %d want 400", badName, w.Code)
		}
	}

	// 3. EditClient validation errors return 400 (not 500).
	for _, body := range []string{
		`{"traffic_reset_type":"bogus"}`,
		`{"traffic_limit":-10}`,
		`{"name":"bad\rname"}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/edit/"+existingUUID, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("EditClient %s: got %d want 400 (body=%s)", body, w.Code, w.Body.String())
		}
	}

	// 4. parseClientListPage caps huge page numbers.
	if got := parseClientListPage("999999999"); got != maxClientListPage {
		t.Fatalf("parseClientListPage cap = %d, want %d", got, maxClientListPage)
	}
}
