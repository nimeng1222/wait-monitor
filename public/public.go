package public

import (
	"embed"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/ratelimit"
	"github.com/wait/wait/utils/sharetoken"
)

//go:embed defaultTheme
var PublicFS embed.FS

var loadDefaultThemeFS = func() (fs.FS, error) {
	return fs.Sub(PublicFS, "defaultTheme")
}

// 常量定义
const (
	DataDir      = "./data"
	ThemesDir    = "theme"
	FaviconFile  = "favicon.ico"
	DefaultTheme = "default"

	// 主题内部结构定义
	DistDir           = "dist"       // 静态资源存放目录
	IndexFile         = "index.html" // 相对于 DistDir
	maxIndexHTMLBytes = 2 << 20
)

const retirementServiceWorker = `self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => {
  event.waitUntil(
    self.registration.unregister().then(async () => {
      const clients = await self.clients.matchAll({ type: "window" });
      await Promise.all(clients.map((client) => client.navigate(client.url)));
    }),
  );
});
`

var (
	titleTagPattern         = regexp.MustCompile(`(?is)<title>.*?</title>`)
	metaDescriptionPattern  = regexp.MustCompile(`(?is)<meta\b[^>]*\bname=["']description["'][^>]*>`)
	validThemeIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	tempShareAttemptLimiter = ratelimit.New(
		ratelimit.WithMaxBurst(5),
		ratelimit.WithWindow(time.Minute),
	)
	auditTempShareExchange = auditlog.Log
)

func isValidThemeID(themeID string) bool {
	return validThemeIDPattern.MatchString(themeID)
}

func isSandboxThemeAssetExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".htm", ".svg":
		return true
	default:
		return false
	}
}

func cleanThemeRelativePath(relativePath string) (string, bool) {
	if strings.ContainsRune(relativePath, '\x00') || strings.ContainsRune(relativePath, '\\') {
		return "", false
	}
	clean := strings.TrimPrefix(path.Clean("/"+relativePath), "/")
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func buildTempKeyCleanRedirect(c *gin.Context) string {
	// Collapse leading slashes to prevent open-redirect via //evil.example.
	redirectPath := "/" + strings.TrimLeft(c.Request.URL.Path, "/")
	q := c.Request.URL.Query()
	q.Del("temp_key")
	if encoded := q.Encode(); encoded != "" {
		redirectPath += "?" + encoded
	}
	return redirectPath
}

// exchangeTempShareToken converts a valid URL credential to an HttpOnly
// cookie and redirects with 303 See Other to strip ?temp_key= from the URL
// (eliminating same-origin Referer and browser-history leakage).
// The limiter budget is cleared only after a successful exchange, so
// it tracks consecutive failures without penalizing ordinary page loads.
// review-2026-08-16 P3-16 / review-2026-12-10 W-M3
func exchangeTempShareToken(c *gin.Context) bool {
	tempKey := c.Query("temp_key")
	if tempKey == "" {
		return true
	}

	clientIP := c.ClientIP()
	allowed, retryAfter := tempShareAttemptLimiter.Allow(clientIP)
	if !allowed {
		seconds := int((retryAfter + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		c.Header("Retry-After", strconv.Itoa(seconds))
		auditTempShareExchange(clientIP, "", "temporary share token exchange rate limited", "auth")
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
			"code":    http.StatusTooManyRequests,
			"message": "Too many temporary share attempts, please retry later",
		})
		return false
	}

	expiresAt, expireErr := config.GetAs[int64](config.TemporyShareTokenExpireAtKey, 0)
	storedToken, tokenErr := config.GetAs[string](config.TemporyShareTokenKey, "")
	// 存储值可能是哈希（新格式）或历史明文令牌（review-2026-10-25 D3）。
	if expireErr != nil || tokenErr != nil || expiresAt <= time.Now().Unix() || !sharetoken.MatchesStored(tempKey, storedToken) {
		auditTempShareExchange(clientIP, "", "failed temporary share token exchange", "auth")
		return true
	}

	expireSeconds := int(expiresAt - time.Now().Unix())
	utils.SetCookieSameSite(c, "temp_key", tempKey, expireSeconds, "/", "", true, http.SameSiteLaxMode)
	tempShareAttemptLimiter.Reset(clientIP)
	auditTempShareExchange(clientIP, "", "accepted temporary share token", "auth")
	c.Redirect(http.StatusSeeOther, buildTempKeyCleanRedirect(c))
	return false
}

func replaceOrInjectTitle(htmlStr string, escapedTitle string) string {
	titleTag := "<title>" + escapedTitle + "</title>"
	if titleTagPattern.MatchString(htmlStr) {
		// review-2026-11-30 P3: use ReplaceAllLiteralString so $ sequences in site title are not expanded.
		return titleTagPattern.ReplaceAllLiteralString(htmlStr, titleTag)
	}
	return strings.Replace(htmlStr, "</head>", titleTag+"</head>", 1)
}

func replaceOrInjectDescription(htmlStr string, escapedDescription string) string {
	descriptionTag := `<meta name="description" content="` + escapedDescription + `" />`
	if metaDescriptionPattern.MatchString(htmlStr) {
		// review-2026-11-30 P3: use ReplaceAllLiteralString so $ sequences in site description are not expanded.
		return metaDescriptionPattern.ReplaceAllLiteralString(htmlStr, descriptionTag)
	}
	return strings.Replace(htmlStr, "</head>", descriptionTag+"</head>", 1)
}

func init() {
	_ = os.MkdirAll("./data/theme", 0o700)
}

// isSafePath 验证路径是否在指定的基础目录内，防止路径穿透攻击
func isSafePath(basePath, targetPath string) bool {
	// 获取基础目录的绝对路径
	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return false
	}

	// 清理目标路径，移除 ../ 等
	cleanTarget := filepath.Clean(targetPath)

	// 拼接完整路径
	fullPath := filepath.Join(absBase, cleanTarget)

	// 获取绝对路径
	absTarget, err := filepath.Abs(fullPath)
	if err != nil {
		return false
	}

	// 检查目标路径是否以基础路径开头
	// 使用 filepath.Rel 更可靠地检查路径关系
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}

	// 如果相对路径以 .. 开头，说明目标在基础目录之外
	return !strings.HasPrefix(rel, "..") && rel != ".."
}

// Static 注册静态资源和 SPA 路由处理
func Static(r *gin.RouterGroup, noRoute func(handlers ...gin.HandlerFunc)) {
	// 初始化嵌入式文件系统，指向 defaultTheme 根目录
	// 假设 defaultTheme 内部结构也是: dist/, theme.json 等
	defaultThemeFS, err := loadDefaultThemeFS()
	if err != nil {
		log.Printf("failed to load embedded default theme assets: %v", err)
		noRoute(func(c *gin.Context) {
			c.String(http.StatusInternalServerError, "Embedded frontend assets are missing.")
		})
		return
	}

	getConfig := func() map[string]any {
		cfg, err := config.GetMany(map[string]any{
			config.DescriptionKey: "A simple server monitor tool.",
			config.CustomHeadKey:  "",
			config.CustomBodyKey:  "",
			config.SitenameKey:    "wait",
			config.ThemeKey:       DefaultTheme,
			config.PrivateSiteKey: false,
		})
		if err != nil || cfg == nil {
			// Fail closed on private_site if config read fails.
			return map[string]any{
				config.DescriptionKey: "A simple server monitor tool.",
				config.CustomHeadKey:  "",
				config.CustomBodyKey:  "",
				config.SitenameKey:    "wait",
				config.ThemeKey:       DefaultTheme,
				config.PrivateSiteKey: true,
			}
		}
		return cfg
	}

	// readThemeBytes reads a bounded file from a custom theme via os.OpenRoot,
	// falling back to embedded defaultThemeFS. review-2026-12-10
	readThemeBytes := func(themeID string, relativePath string, maxBytes int64) ([]byte, bool) {
		if !isValidThemeID(themeID) {
			return nil, false
		}
		cleanRel, ok := cleanThemeRelativePath(relativePath)
		if !ok {
			return nil, false
		}

		if themeID != DefaultTheme {
			themeBasePath := filepath.Join(DataDir, ThemesDir, themeID)
			if root, err := os.OpenRoot(themeBasePath); err == nil {
				var localBytes []byte
				var localOK bool
				func() {
					defer root.Close()
					f, openErr := root.Open(cleanRel)
					if openErr != nil {
						return
					}
					defer f.Close()
					info, statErr := f.Stat()
					if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
						return
					}
					data, readErr := io.ReadAll(io.LimitReader(f, maxBytes+1))
					if readErr == nil && int64(len(data)) <= maxBytes {
						localBytes = data
						localOK = true
					}
				}()
				if localOK {
					return localBytes, true
				}
			}
		}

		if content, err := fs.ReadFile(defaultThemeFS, cleanRel); err == nil && int64(len(content)) <= maxBytes {
			return content, true
		}
		return nil, false
	}

	// serveThemeAsset streams a theme asset via http.ServeContent using os.OpenRoot
	// (preventing symlink escapes and avoiding full-file RAM buffering).
	// When sandboxMarkup is true, .html/.htm/.svg responses receive CSP: sandbox.
	// review-2026-12-10
	serveThemeAsset := func(c *gin.Context, themeID string, relativePath string, allowDefaultFallback bool, sandboxMarkup bool) bool {
		if !isValidThemeID(themeID) {
			return false
		}
		cleanRel, ok := cleanThemeRelativePath(relativePath)
		if !ok {
			return false
		}

		applyHeaders := func(ext string) {
			if mt := mime.TypeByExtension(ext); mt != "" {
				c.Header("Content-Type", mt)
			}
			if sandboxMarkup && isSandboxThemeAssetExt(ext) {
				c.Header("Content-Security-Policy", "sandbox")
			}
		}

		if themeID != DefaultTheme {
			themeBasePath := filepath.Join(DataDir, ThemesDir, themeID)
			if root, err := os.OpenRoot(themeBasePath); err == nil {
				served := false
				func() {
					defer root.Close()
					f, openErr := root.Open(cleanRel)
					if openErr != nil {
						return
					}
					defer f.Close()
					info, statErr := f.Stat()
					if statErr != nil || !info.Mode().IsRegular() {
						return
					}
					applyHeaders(path.Ext(cleanRel))
					http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), f)
					served = true
				}()
				if served {
					return true
				}
			}
			if !allowDefaultFallback {
				return false
			}
		}

		f, err := defaultThemeFS.Open(cleanRel)
		if err != nil {
			return false
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			return false
		}
		applyHeaders(path.Ext(cleanRel))
		if rs, ok := f.(io.ReadSeeker); ok {
			http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), rs)
			return true
		}
		content, err := io.ReadAll(io.LimitReader(f, 32<<20))
		if err != nil {
			return false
		}
		c.Data(http.StatusOK, mime.TypeByExtension(path.Ext(cleanRel)), content)
		return true
	}

	// 核心逻辑：渲染 Index.html
	serveIndex := func(c *gin.Context) {
		reqPath := c.Request.URL.Path
		cfg := getConfig()

		currentTheme, _ := cfg[config.ThemeKey].(string)
		if !isValidThemeID(currentTheme) {
			currentTheme = DefaultTheme
		}
		shouldReplace := true

		// 特殊页面：强制使用 default 主题，且不进行内容替换
		if strings.HasPrefix(reqPath, "/admin") {
			currentTheme = DefaultTheme
			shouldReplace = false
		}

		// 获取 dist/index.html (相对于主题根目录)
		targetFile := path.Join(DistDir, IndexFile)
		content, exists := readThemeBytes(currentTheme, targetFile, maxIndexHTMLBytes)

		if !exists {
			c.String(http.StatusNotFound, "Index file missing.")
			return
		}

		// 如果不替换，直接返回原始内容
		if !shouldReplace {
			c.Data(http.StatusOK, "text/html; charset=utf-8", content)
			return
		}

		// 执行 HTML 内容替换
		htmlStr := string(content)
		sitename, _ := cfg[config.SitenameKey].(string)
		description, _ := cfg[config.DescriptionKey].(string)
		escapedSitename := html.EscapeString(sitename)
		escapedDescription := html.EscapeString(description)

		customHead, _ := cfg[config.CustomHeadKey].(string)
		customBody, _ := cfg[config.CustomBodyKey].(string)
		// review-2026-12-10 M-H5: when private_site=true, skip custom_head/custom_body
		// injection for unauthenticated visitors without a valid admin session or temp_key.
		privateSite, _ := cfg[config.PrivateSiteKey].(bool)
		if privateSite && api.GetRole(c) != api.RoleAdmin && !api.ValidateTempKeyCookie(c) {
			customHead = ""
			customBody = ""
		} else {
			if config.ValidateCustomHTML(customHead) != nil {
				customHead = ""
			}
			if config.ValidateCustomHTML(customBody) != nil {
				customBody = ""
			}
		}

		htmlStr = replaceOrInjectTitle(htmlStr, escapedSitename)
		htmlStr = replaceOrInjectDescription(htmlStr, escapedDescription)
		replacer := strings.NewReplacer(
			"</head>", customHead+"</head>",
			"</body>", customBody+"</body>",
		)

		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(replacer.Replace(htmlStr)))
	}

	// ================= 路由定义 =================

	// review-2026-08-16 P2-17: retire the legacy precache worker instead of
	// serving index.html when an existing browser checks it for updates.
	r.GET("/sw.js", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store, max-age=0")
		c.Header("Service-Worker-Allowed", "/")
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", []byte(retirementServiceWorker))
	})

	// 1. Favicon 优先策略
	r.GET("/favicon.ico", func(c *gin.Context) {
		// 优先：./data/favicon.ico（通过 os.OpenRoot 防符号链接越界）
		if root, err := os.OpenRoot(DataDir); err == nil {
			served := false
			func() {
				defer root.Close()
				f, openErr := root.Open(FaviconFile)
				if openErr != nil {
					return
				}
				defer f.Close()
				info, statErr := f.Stat()
				if statErr != nil || !info.Mode().IsRegular() {
					return
				}
				http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), f)
				served = true
			}()
			if served {
				return
			}
		}

		cfg := getConfig()
		currentTheme, _ := cfg[config.ThemeKey].(string)
		themeFaviconPath := path.Join(DistDir, FaviconFile)
		if serveThemeAsset(c, currentTheme, themeFaviconPath, true, false) {
			return
		}

		c.Status(http.StatusNotFound)
	})

	// 2. 静态资源路由 /themes/:id/*path
	// 允许访问激活主题资源；未激活主题仅限已认证管理员读取（如主题管理页预览图）。
	// .html/.htm/.svg 一律附带 Content-Security-Policy: sandbox（review-2026-12-10）。
	r.GET("/themes/:id/*path", func(c *gin.Context) {
		themeID := c.Param("id")
		if !isValidThemeID(themeID) {
			c.Status(http.StatusNotFound)
			return
		}
		filePath := c.Param("path")
		cfg := getConfig()
		currentTheme, _ := cfg[config.ThemeKey].(string)
		if !isValidThemeID(currentTheme) {
			currentTheme = DefaultTheme
		}
		isAdmin := api.GetRole(c) == api.RoleAdmin
		if themeID != currentTheme && !isAdmin {
			c.Status(http.StatusNotFound)
			return
		}

		allowFallback := themeID == DefaultTheme
		if serveThemeAsset(c, themeID, filePath, allowFallback, true) {
			return
		}
		c.Status(http.StatusNotFound)
	})

	// 3. SPA 路由 (noRoute)
	noRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet {
			c.Status(http.StatusNotFound)
			return
		}
		if !exchangeTempShareToken(c) {
			return
		}
		reqPath := c.Request.URL.Path
		cfg := getConfig()
		currentTheme, _ := cfg[config.ThemeKey].(string)
		if !isValidThemeID(currentTheme) {
			currentTheme = DefaultTheme
		}

		// SPA 静态资源回退（流式传输，避免整文件读入内存）
		distPath := path.Join(DistDir, reqPath)
		if serveThemeAsset(c, currentTheme, distPath, true, false) {
			return
		}

		// review-2026-08-16 P2-17: missing asset-like paths must not receive
		// index.html, which is invalid for scripts, styles, images, and workers.
		if path.Ext(reqPath) != "" {
			c.Status(http.StatusNotFound)
			return
		}

		// 路由 (如 /dashboard, /settings) -> 返回 index.html
		serveIndex(c)
	})
}
