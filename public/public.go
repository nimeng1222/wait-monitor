package public

import (
	"embed"
	"html"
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
	DistDir   = "dist"       // 静态资源存放目录
	IndexFile = "index.html" // 相对于 DistDir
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
	tempShareAttemptLimiter = ratelimit.New(
		ratelimit.WithMaxBurst(5),
		ratelimit.WithWindow(time.Minute),
	)
	auditTempShareExchange = auditlog.Log
)

// exchangeTempShareToken converts a valid URL credential to an HttpOnly
// cookie. The limiter budget is cleared only after a successful exchange, so
// it tracks consecutive failures without penalizing ordinary page loads.
// review-2026-08-16 P3-16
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
	return true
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
		cfg, _ := config.GetMany(map[string]any{
			config.DescriptionKey: "A simple server monitor tool.",
			config.CustomHeadKey:  "",
			config.CustomBodyKey:  "",
			config.SitenameKey:    "wait",
			config.ThemeKey:       DefaultTheme,
		})
		return cfg
	}

	// 核心逻辑：获取文件内容
	// filePath: 相对于主题根目录的路径 (例如 "theme.json" 或 "dist/assets/a.js")
	// 返回: content, contentType, exists
	getFileContent := func(themeID string, relativePath string) ([]byte, string, bool) {
		cleanPath := strings.TrimPrefix(relativePath, "/")

		cleanPath = filepath.Clean(cleanPath)

		if themeID != DefaultTheme {
			if strings.Contains(themeID, "..") || strings.Contains(themeID, "/") || strings.Contains(themeID, "\\") {
				return nil, "", false
			}

			themeBasePath := filepath.Join(DataDir, ThemesDir, themeID)

			if !isSafePath(themeBasePath, cleanPath) {
				return nil, "", false
			}

			localPath := filepath.Join(themeBasePath, cleanPath)
			// 检查文件是否存在且不是目录
			if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
				content, err := os.ReadFile(localPath)
				if err == nil {
					return content, mime.TypeByExtension(filepath.Ext(localPath)), true
				}
			}
			// 本地文件不存在，或读取失败 -> 继续向下回退
		}

		// 2. 尝试从嵌入式 defaultTheme/{cleanPath} 读取
		// fs.ReadFile 处理 embed 路径时使用 "/"
		embedPath := filepath.ToSlash(cleanPath)

		if strings.Contains(embedPath, "..") {
			return nil, "", false
		}

		if content, err := fs.ReadFile(defaultThemeFS, embedPath); err == nil {
			return content, mime.TypeByExtension(filepath.Ext(embedPath)), true
		}

		return nil, "", false
	}

	// 核心逻辑：渲染 Index.html
	serveIndex := func(c *gin.Context) {
		reqPath := c.Request.URL.Path
		cfg := getConfig()

		currentTheme := cfg[config.ThemeKey].(string)
		shouldReplace := true

		// 特殊页面：强制使用 default 主题，且不进行内容替换
		if strings.HasPrefix(reqPath, "/admin") {
			currentTheme = DefaultTheme
			shouldReplace = false
		}

		// 获取 dist/index.html (相对于主题根目录)
		targetFile := path.Join(DistDir, IndexFile)
		content, _, exists := getFileContent(currentTheme, targetFile)

		if !exists {
			c.String(http.StatusNotFound, "Index file missing (checked %s/dist/index.html and default).", currentTheme)
			return
		}

		// 如果不替换，直接返回原始内容
		if !shouldReplace {
			c.Data(http.StatusOK, "text/html; charset=utf-8", content)
			return
		}

		// 执行 HTML 内容替换
		htmlStr := string(content)
		escapedSitename := html.EscapeString(cfg[config.SitenameKey].(string))
		escapedDescription := html.EscapeString(cfg[config.DescriptionKey].(string))
		customHead, _ := cfg[config.CustomHeadKey].(string)
		if config.ValidateCustomHTML(customHead) != nil {
			customHead = ""
		}
		customBody, _ := cfg[config.CustomBodyKey].(string)
		if config.ValidateCustomHTML(customBody) != nil {
			customBody = ""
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
		// 优先：./data/favicon.ico
		localFavicon := filepath.Join(DataDir, FaviconFile)
		if _, err := os.Stat(localFavicon); err == nil {
			c.File(localFavicon)
			return
		}

		// 其次：当前主题的 dist/favicon.ico 或 theme_root/favicon.ico ?
		// 通常构建后的资源在 dist 中，这里假设优先找 dist 内的，如果你的 favicon 在根目录，去掉 DistDir 拼接即可
		cfg := getConfig()
		themeFaviconPath := path.Join(DistDir, FaviconFile)
		content, mimeType, exists := getFileContent(cfg[config.ThemeKey].(string), themeFaviconPath)
		if exists {
			c.Data(http.StatusOK, mimeType, content)
			return
		}

		c.Status(http.StatusNotFound)
	})

	// 2. 静态资源路由 /themes/:id/*path
	// 允许访问 /themes/MyTheme/theme.json 和 /themes/MyTheme/dist/assets/a.js
	r.GET("/themes/:id/*path", func(c *gin.Context) {
		themeID := c.Param("id")
		// c.Param("path") 包含了开头的 /，getFileContent 会处理
		filePath := c.Param("path")

		content, mimeType, exists := getFileContent(themeID, filePath)
		if exists {
			c.Data(http.StatusOK, mimeType, content)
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
		currentTheme := cfg[config.ThemeKey].(string)

		// SPA 静态资源回退
		distPath := path.Join(DistDir, reqPath)

		content, mimeType, exists := getFileContent(currentTheme, distPath)
		if exists {
			c.Data(http.StatusOK, mimeType, content)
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
