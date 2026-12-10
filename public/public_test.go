package public

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils/sharetoken"
)

func isolateTempShareLimiter(t *testing.T) *[]string {
	t.Helper()
	tempShareAttemptLimiter.ResetForTests()
	originalAudit := auditTempShareExchange
	events := []string{}
	auditTempShareExchange = func(_, _, message, _ string) {
		events = append(events, message)
	}
	t.Cleanup(func() {
		auditTempShareExchange = originalAudit
		tempShareAttemptLimiter.ResetForTests()
	})
	return &events
}

func TestStaticTempKeySetsHttpOnlyCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	isolateTempShareLimiter(t)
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
	token := strings.Repeat("A", sharetoken.EncodedLength)
	if err := config.SetMany(map[string]any{
		"tempory_share_token":           token,
		"tempory_share_token_expire_at": expiresAt,
	}); err != nil {
		t.Fatalf("failed to seed temporary share token config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/dashboard?temp_key="+token, nil)
	req.Host = "panel.example.test"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected temp key request to redirect with 303 See Other, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/dashboard" {
		t.Fatalf("expected temp_key to be stripped from Location, got %q", loc)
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
	isolateTempShareLimiter(t)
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
		"tempory_share_token":           strings.Repeat("A", sharetoken.EncodedLength),
		"tempory_share_token_expire_at": expiresAt,
	}); err != nil {
		t.Fatalf("failed to seed temporary share token config: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req, _ := http.NewRequest(http.MethodGet, "/dashboard?temp_key="+strings.Repeat("B", sharetoken.EncodedLength), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "temp_key" {
			t.Fatalf("expected mismatched temp key to be ignored, got cookie %#v", cookie)
		}
	}
}

func TestStaticTempKeyFailuresAreRateLimitedAndAudited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	events := isolateTempShareLimiter(t)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}
	originalToken, _ := config.GetAs[string](config.TemporyShareTokenKey, "")
	originalExpireAt, _ := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0)
	t.Cleanup(func() {
		_ = config.SetMany(map[string]any{
			config.TemporyShareTokenKey:         originalToken,
			config.TemporyShareTokenExpireAtKey: originalExpireAt,
		})
	})
	validToken := strings.Repeat("A", sharetoken.EncodedLength)
	wrongToken := strings.Repeat("B", sharetoken.EncodedLength)
	if err := config.SetMany(map[string]any{
		config.TemporyShareTokenKey:         validToken,
		config.TemporyShareTokenExpireAtKey: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("seed temporary share token: %v", err)
	}

	router := gin.New()
	Static(router.Group("/"), router.NoRoute)
	doRequest := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/?temp_key="+token, nil)
		req.RemoteAddr = "192.0.2.10:1234"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 4; i++ {
		if w := doRequest(wrongToken); w.Code != http.StatusOK {
			t.Fatalf("failure %d status = %d", i+1, w.Code)
		}
	}
	if w := doRequest(validToken); w.Code != http.StatusSeeOther || len(w.Result().Cookies()) == 0 || w.Header().Get("Location") != "/" {
		t.Fatalf("valid exchange did not redirect cleanly or reset failure budget: status=%d loc=%q", w.Code, w.Header().Get("Location"))
	}
	for i := 0; i < 5; i++ {
		if w := doRequest(wrongToken); w.Code != http.StatusOK {
			t.Fatalf("post-reset failure %d status = %d", i+1, w.Code)
		}
	}
	limited := doRequest(wrongToken)
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("limited response = %d headers=%v", limited.Code, limited.Header())
	}
	if len(*events) != 11 {
		t.Fatalf("audit event count = %d, want 11: %v", len(*events), *events)
	}
	if (*events)[len(*events)-1] != "temporary share token exchange rate limited" {
		t.Fatalf("last audit event = %q", (*events)[len(*events)-1])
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

func TestStaticRetiresLegacyServiceWorker(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected retirement service worker, got %d", w.Code)
	}
	if contentType := w.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/javascript") {
		t.Fatalf("expected JavaScript content type, got %q", contentType)
	}
	if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "no-store, max-age=0" {
		t.Fatalf("expected non-cacheable service worker, got %q", cacheControl)
	}
	if scope := w.Header().Get("Service-Worker-Allowed"); scope != "/" {
		t.Fatalf("expected root service worker scope, got %q", scope)
	}
	if body := w.Body.String(); !strings.Contains(body, "registration.unregister()") || !strings.Contains(body, "client.navigate(client.url)") {
		t.Fatalf("expected service worker to unregister and refresh clients, got %q", body)
	}
}

func TestStaticDoesNotFallbackForMissingAsset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected missing asset to return 404, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "<html") {
		t.Fatalf("expected missing asset not to receive the SPA index, got %q", w.Body.String())
	}
}

func TestStaticStillFallsBackForClientRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("failed to initialize test db: %v", err)
	}

	router := gin.New()
	group := router.Group("/")
	Static(group, router.NoRoute)

	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected extensionless client route to serve SPA index, got %d", w.Code)
	}
	if contentType := w.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
		t.Fatalf("expected SPA index content type, got %q", contentType)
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

// TestReplaceOrInjectTitleAndDescriptionPreserveDollarSequences verifies review-2026-11-30 P3:
// ReplaceAllLiteralString must not expand $& or $1 in site title or description.
func TestReplaceOrInjectTitleAndDescriptionPreserveDollarSequences(t *testing.T) {
	base := `<html><head><title>Old</title><meta name="description" content="OldDesc" /></head><body></body></html>`
	outTitle := replaceOrInjectTitle(base, `Price $100 / $&`)
	if !strings.Contains(outTitle, `<title>Price $100 / $&</title>`) {
		t.Fatalf("title expanded $ sequence: %q", outTitle)
	}
	outDesc := replaceOrInjectDescription(base, `Save $1 & $& today`)
	if !strings.Contains(outDesc, `<meta name="description" content="Save $1 & $& today" />`) {
		t.Fatalf("description expanded $ sequence: %q", outDesc)
	}
}

func TestStaticPrivateSiteSkipsCustomHTMLForUnauthenticatedVisitors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("init db: %v", err)
	}

	origPrivate, _ := config.GetAs[bool](config.PrivateSiteKey, false)
	origHead, _ := config.GetAs[string](config.CustomHeadKey, "")
	origBody, _ := config.GetAs[string](config.CustomBodyKey, "")
	t.Cleanup(func() {
		_ = config.SetMany(map[string]any{
			config.PrivateSiteKey: origPrivate,
			config.CustomHeadKey:  origHead,
			config.CustomBodyKey:  origBody,
		})
	})

	if err := config.SetMany(map[string]any{
		config.PrivateSiteKey: true,
		config.CustomHeadKey:  `<meta name="custom-probe" content="secret-head">`,
		config.CustomBodyKey:  `<div class="custom-probe">secret-body</div>`,
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Admin") == "1" {
			c.Set("role", api.RoleAdmin)
		}
		c.Next()
	})
	Static(router.Group("/"), router.NoRoute)

	// Unauthenticated guest: custom_head and custom_body must be omitted.
	guestW := httptest.NewRecorder()
	router.ServeHTTP(guestW, httptest.NewRequest(http.MethodGet, "/", nil))
	if guestW.Code != http.StatusOK {
		t.Fatalf("guest status = %d", guestW.Code)
	}
	if strings.Contains(guestW.Body.String(), "secret-head") || strings.Contains(guestW.Body.String(), "secret-body") {
		t.Fatalf("unauthenticated visitor received custom HTML under private_site=true")
	}

	// Authenticated admin: custom_head and custom_body are injected.
	adminReq := httptest.NewRequest(http.MethodGet, "/", nil)
	adminReq.Header.Set("X-Test-Admin", "1")
	adminW := httptest.NewRecorder()
	router.ServeHTTP(adminW, adminReq)
	if !strings.Contains(adminW.Body.String(), "secret-head") || !strings.Contains(adminW.Body.String(), "secret-body") {
		t.Fatalf("admin did not receive custom HTML under private_site=true")
	}
}

func TestThemesRouteRestrictsInactiveThemesSandboxesSVGAndBlocksSymlinkEscape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if _, err := dbcore.GetDB(); err != nil {
		t.Fatalf("init db: %v", err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origTheme, _ := config.GetAs[string](config.ThemeKey, DefaultTheme)
	if err := config.Set(config.ThemeKey, DefaultTheme); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = config.Set(config.ThemeKey, origTheme) })

	// Create an installed inactive theme with an SVG preview and an escaping symlink.
	inactiveDir := filepath.Join(tmp, "data", "theme", "inactive-theme")
	if err := os.MkdirAll(inactiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inactiveDir, "preview.svg"), []byte("<svg></svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(tmp, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(inactiveDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Admin") == "1" {
			c.Set("role", api.RoleAdmin)
		}
		c.Next()
	})
	Static(router.Group("/"), router.NoRoute)

	// Invalid theme ID '.' must be rejected.
	dotW := httptest.NewRecorder()
	router.ServeHTTP(dotW, httptest.NewRequest(http.MethodGet, "/themes/./wait-theme.json", nil))
	if dotW.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for '.' theme ID, got %d", dotW.Code)
	}

	// Guest cannot access inactive theme assets.
	guestW := httptest.NewRecorder()
	router.ServeHTTP(guestW, httptest.NewRequest(http.MethodGet, "/themes/inactive-theme/preview.svg", nil))
	if guestW.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for guest fetching inactive theme, got %d", guestW.Code)
	}

	// Admin CAN fetch inactive theme preview, and SVG gets CSP: sandbox.
	adminReq := httptest.NewRequest(http.MethodGet, "/themes/inactive-theme/preview.svg", nil)
	adminReq.Header.Set("X-Test-Admin", "1")
	adminW := httptest.NewRecorder()
	router.ServeHTTP(adminW, adminReq)
	if adminW.Code != http.StatusOK {
		t.Fatalf("expected admin to fetch inactive theme preview, got %d", adminW.Code)
	}
	if csp := adminW.Header().Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("expected CSP sandbox for SVG on /themes/:id/*path, got %q", csp)
	}

	// Symlink escaping themeBasePath must be blocked even for admin via os.OpenRoot.
	leakReq := httptest.NewRequest(http.MethodGet, "/themes/inactive-theme/leak.txt", nil)
	leakReq.Header.Set("X-Test-Admin", "1")
	leakW := httptest.NewRecorder()
	router.ServeHTTP(leakW, leakReq)
	if leakW.Code != http.StatusNotFound || strings.Contains(leakW.Body.String(), "TOP-SECRET") {
		t.Fatalf("symlink escaped theme root: status=%d body=%q", leakW.Code, leakW.Body.String())
	}
}
