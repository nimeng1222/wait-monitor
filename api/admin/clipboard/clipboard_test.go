package clipboard

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	clipboardDB "github.com/wait/wait/database/clipboard"
	"github.com/wait/wait/database/models"
)

func TestUpdateClipboardRejectsUnsupportedFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	seed := &models.Clipboard{
		Name:   "case",
		Text:   "before",
		Weight: 1,
		Remark: "remark",
	}
	if err := clipboardDB.CreateClipboard(seed); err != nil {
		t.Fatalf("failed to create clipboard seed: %v", err)
	}
	defer func() {
		_ = clipboardDB.DeleteClipboard(seed.Id)
	}()

	router := gin.New()
	router.POST("/api/admin/clipboard/:id", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		UpdateClipboard(c)
	})

	payload := map[string]any{
		"text":       "after",
		"created_at": "forbidden",
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/clipboard/"+strconv.Itoa(seed.Id), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected unsupported clipboard field to be rejected, got %d: %s", w.Code, w.Body.String())
	}
}

// review-2026-12-10: all 4 clipboard write handlers reject missing requesterUUID
// BEFORE mutating the DB, CreateClipboard uses an explicit DTO (ignoring id),
// and ListClipboard enforces bounded pagination.
func TestClipboardPreAuthGuardDTOAndPagination(t *testing.T) {
	gin.SetMode(gin.TestMode)

	seed := &models.Clipboard{Name: "preauth-clip", Text: "keep-me", Weight: 1}
	if err := clipboardDB.CreateClipboard(seed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clipboardDB.DeleteClipboard(seed.Id) })

	rNoAuth := gin.New()
	rNoAuth.POST("/clipboard", CreateClipboard)
	rNoAuth.POST("/clipboard/:id", UpdateClipboard)
	rNoAuth.POST("/clipboard/:id/remove", DeleteClipboard)
	rNoAuth.POST("/clipboard/remove", BatchDeleteClipboard)

	cases := []struct {
		path string
		body string
	}{
		{"/clipboard", `{"name":"unauth","text":"bad"}`},
		{"/clipboard/" + strconv.Itoa(seed.Id), `{"text":"mutated"}`},
		{"/clipboard/" + strconv.Itoa(seed.Id) + "/remove", `{}`},
		{"/clipboard/remove", `{"ids":[` + strconv.Itoa(seed.Id) + `]}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		rNoAuth.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without uuid: got %d want 401", tc.path, w.Code)
		}
	}
	// Seed must remain intact in DB.
	got, err := clipboardDB.GetClipboardByID(seed.Id)
	if err != nil || got.Text != "keep-me" {
		t.Fatalf("seed mutated despite 401: got=%+v err=%v", got, err)
	}

	// CreateClipboard ignores client-supplied id via explicit DTO.
	rAuth := gin.New()
	rAuth.Use(func(c *gin.Context) { c.Set("uuid", "admin-1"); c.Next() })
	rAuth.POST("/clipboard", CreateClipboard)
	rAuth.GET("/clipboard", ListClipboard)

	wCreate := httptest.NewRecorder()
	reqCreate := httptest.NewRequest(http.MethodPost, "/clipboard", bytes.NewBufferString(`{"id":999999,"name":"dto-clip","text":"hello"}`))
	reqCreate.Header.Set("Content-Type", "application/json")
	rAuth.ServeHTTP(wCreate, reqCreate)
	if wCreate.Code != http.StatusOK {
		t.Fatalf("CreateClipboard failed: %d %s", wCreate.Code, wCreate.Body.String())
	}
	var createResp struct {
		Data models.Clipboard `json:"data"`
	}
	if err := json.Unmarshal(wCreate.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	if createResp.Data.Id == 999999 || createResp.Data.Id == 0 {
		t.Fatalf("expected auto-assigned id (not mass-assigned 999999), got %d", createResp.Data.Id)
	}
	t.Cleanup(func() { _ = clipboardDB.DeleteClipboard(createResp.Data.Id) })

	// ListClipboard enforces page cap and limit cap.
	wBadPage := httptest.NewRecorder()
	rAuth.ServeHTTP(wBadPage, httptest.NewRequest(http.MethodGet, "/clipboard?page=100001", nil))
	if wBadPage.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on page > %d, got %d", maxClipboardListPage, wBadPage.Code)
	}
	wList := httptest.NewRecorder()
	rAuth.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/clipboard?limit=9999&page=1", nil))
	if wList.Code != http.StatusOK || wList.Header().Get("X-Limit") != strconv.Itoa(maxClipboardListLimit) {
		t.Fatalf("expected limit capped to %d, got status=%d X-Limit=%q", maxClipboardListLimit, wList.Code, wList.Header().Get("X-Limit"))
	}
}
