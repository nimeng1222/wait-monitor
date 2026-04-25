package public

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
)

func TestStaticTempKeySetsHttpOnlyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpireAt, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpireAt,
		})
	}()

	expiresAt := time.Now().Add(5 * time.Minute).Unix()
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           "temporary-share-token",
		"tempory_share_token_expire_at": expiresAt,
	}); err != nil {
		t.Fatalf("failed to seed temporary share token config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/dashboard?temp_key=temporary-share-token", nil)
	req.Host = "panel.example.test"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected temp key request to serve spa index, got %d", w.Code)
	}

	var tempCookie *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "temp_key" {
			tempCookie = cookie
			break
		}
	}
	if tempCookie == nil {
		t.Fatal("expected temp_key cookie to be set")
	}
	if !tempCookie.HttpOnly {
		t.Fatalf("expected temp_key cookie to be httpOnly, got %#v", tempCookie)
	}
	if tempCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected temp_key cookie to use lax same-site, got %#v", tempCookie)
	}
	if !tempCookie.Secure {
		t.Fatalf("expected temp_key cookie to be secure behind forwarded https, got %#v", tempCookie)
	}
}

func TestStaticTempKeyDoesNotSetCookieForMismatchedToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	originalToken, _ := config.GetAs[string]("tempory_share_token", "")
	originalExpireAt, _ := config.GetAs[int64]("tempory_share_token_expire_at", 0)
	defer func() {
		_ = config.SetMany(map[string]any{
			"tempory_share_token":           originalToken,
			"tempory_share_token_expire_at": originalExpireAt,
		})
	}()

	expiresAt := time.Now().Add(5 * time.Minute).Unix()
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           "temporary-share-token",
		"tempory_share_token_expire_at": expiresAt,
	}); err != nil {
		t.Fatalf("failed to seed temporary share token config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/dashboard?temp_key=wrong-token", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "temp_key" {
			t.Fatalf("expected mismatched temp key to be ignored, got cookie %#v", cookie)
		}
	}
}

func TestStaticEscapesTitleAndDescription(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	restoreKeys := map[string]any{}
	for _, key := range []string{config.SitenameKey, config.DescriptionKey, config.CustomHeadKey, config.CustomBodyKey} {
		value, _ := config.GetAs[string](key, "")
		restoreKeys[key] = value
	}
	defer func() {
		_ = config.SetMany(restoreKeys)
	}()

	if err := config.SetMany(map[string]any{
		config.SitenameKey:    `<script>alert("x")</script>`,
		config.DescriptionKey: `<img src=x onerror=alert(1)>`,
		config.CustomHeadKey:  "",
		config.CustomBodyKey:  "",
	}); err != nil {
		t.Fatalf("failed to seed public config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected spa index response, got %d", w.Code)
	}

	body := w.Body.String()
	if strings.Contains(body, `<title><script>alert("x")</script></title>`) {
		t.Fatalf("expected title to be escaped, got raw HTML in response body")
	}
	if !strings.Contains(body, `<title>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;</title>`) {
		t.Fatalf("expected escaped title in response body, got %q", body)
	}
	if strings.Contains(body, `<img src=x onerror=alert(1)>`) {
		t.Fatalf("expected description to be escaped, got raw HTML in response body")
	}
	if !strings.Contains(body, `<meta name="description" content="&lt;img src=x onerror=alert(1)&gt;" />`) {
		t.Fatalf("expected escaped description in response body, got %q", body)
	}
}

func TestStaticDropsUnsafeCustomInjection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	restoreKeys := map[string]any{}
	for _, key := range []string{config.CustomHeadKey, config.CustomBodyKey} {
		value, _ := config.GetAs[string](key, "")
		restoreKeys[key] = value
	}
	defer func() {
		_ = config.SetMany(restoreKeys)
	}()

	if err := config.SetMany(map[string]any{
		config.CustomHeadKey: `<script>alert(1)</script>`,
		config.CustomBodyKey: `<img src="https://example.com/x.png" />`,
	}); err != nil {
		t.Fatalf("failed to seed custom injection config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected spa index response, got %d", w.Code)
	}

	body := w.Body.String()
	if strings.Contains(body, `<script>alert(1)</script>`) {
		t.Fatalf("expected unsafe custom_head to be dropped, got %q", body)
	}
	if strings.Contains(body, `https://example.com/x.png`) {
		t.Fatalf("expected unsafe custom_body to be dropped, got %q", body)
	}
}

func TestStaticReturnsServerErrorWhenEmbeddedAssetsMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalLoader := loadDefaultThemeFS
	loadDefaultThemeFS = func() (fs.FS, error) {
		return nil, errors.New("missing embedded assets")
	}
	defer func() {
		loadDefaultThemeFS = originalLoader
	}()

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when embedded assets are missing, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "Embedded frontend assets are missing.") {
		t.Fatalf("expected missing assets message, got %q", w.Body.String())
	}
}
