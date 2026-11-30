package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/oauth"
	"github.com/wait/wait/utils/secretstore"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestSetOidcProviderFailsClosedOnDecryptErrorAndStripsMaskedOnCreate verifies review-2026-11-30 P1-7.
func TestSetOidcProviderFailsClosedOnDecryptErrorAndStripsMaskedOnCreate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oauth.All()

	keyFile := filepath.Join(t.TempDir(), "secret.key")
	t.Setenv("WAIT_SECRET_KEY_FILE", keyFile)
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.OidcProvider{}); err != nil {
		t.Fatal(err)
	}
	restore := dbcore.OverrideDBForTest(db)
	t.Cleanup(restore)

	router := gin.New()
	router.POST("/api/admin/settings/oidc", SetOidcProvider)

	// 1. Existing undecryptable row must fail closed (500) and remain intact.
	const undecryptable = secretstore.CipherPrefix + "broken-ciphertext"
	if err := db.Create(&models.OidcProvider{Name: "github", Addition: undecryptable}).Error; err != nil {
		t.Fatal(err)
	}
	body1, _ := json.Marshal(models.OidcProvider{
		Name:     "github",
		Addition: `{"client_id":"cid","client_secret":"__masked__"}`,
	})
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/admin/settings/oidc", bytes.NewReader(body1))
	req1.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on existing decrypt error, got %d: %s", w1.Code, w1.Body.String())
	}
	var stillThere models.OidcProvider
	if err := db.First(&stillThere, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	if stillThere.Addition != undecryptable {
		t.Fatalf("existing row was overwritten despite decrypt error: %q", stillThere.Addition)
	}

	// 2. Creating a new row with "__masked__" must never persist literal "__masked__".
	if err := db.Delete(&models.OidcProvider{}, "name = ?", "github").Error; err != nil {
		t.Fatal(err)
	}
	body2, _ := json.Marshal(models.OidcProvider{
		Name:     "github",
		Addition: `{"client_id":"cid","client_secret":"__masked__"}`,
	})
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/admin/settings/oidc", bytes.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200 for new provider, got %d: %s", w2.Code, w2.Body.String())
	}
	loaded, err := database.GetOidcConfigByName("github")
	if err != nil {
		t.Fatalf("load created provider: %v", err)
	}
	if strings.Contains(loaded.Addition, "__masked__") {
		t.Fatalf("literal __masked__ leaked into stored OIDC addition: %q", loaded.Addition)
	}
}
