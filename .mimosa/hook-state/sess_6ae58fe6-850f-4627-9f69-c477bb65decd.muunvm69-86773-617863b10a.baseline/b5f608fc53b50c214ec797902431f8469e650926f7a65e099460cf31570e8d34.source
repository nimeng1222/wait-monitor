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
