package admin

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/public"
	"github.com/wait/wait/utils/httpguard"
)

const (
	maxThemeZipBytes       int64 = 100 << 20
	maxGitHubAPIBodyBytes  int64 = 1 << 20 // review-2026-11-30 P2-2: cap GitHub release API JSON response
	insecureThemeImportEnv       = "WAIT_THEME_ALLOW_INSECURE_HTTP"
)

var validGitHubIdentPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func isValidGitHubIdent(s string) bool {
	return s != "" && s != "." && s != ".." && validGitHubIdentPattern.MatchString(s)
}

var allowInsecureThemeImport = func() bool {
	return strings.EqualFold(os.Getenv(insecureThemeImportEnv), "true") || gin.Mode() == gin.DebugMode
}

func InsecureThemeImportEnabled() bool {
	return allowInsecureThemeImport()
}

func readThemeDataLimited(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxThemeZipBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxThemeZipBytes {
		return nil, fmt.Errorf("主题文件不能超过 %dMB", maxThemeZipBytes>>20)
	}
	return data, nil
}

func createUploadedThemeTempZip(data []byte) (string, error) {
	file, err := os.CreateTemp("", "uploaded_theme-*.zip")
	if err != nil {
		return "", err
	}
	defer file.Close()

	if _, err := file.Write(data); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	if err := file.Chmod(0o600); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// UploadTheme 上传主题
func UploadTheme(c *gin.Context) {
	// 支持 multipart/form-data（字段名 "file"）和 raw body 两种上传方式
	var data []byte
	if strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/") {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxThemeZipBytes)
		file, _, err := c.Request.FormFile("file")
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, "请选择要上传的主题文件")
			return
		}
		defer file.Close()
		data, err = readThemeDataLimited(file)
		if err != nil || len(data) == 0 {
			api.RespondError(c, http.StatusBadRequest, "请选择要上传的主题文件")
			return
		}
	} else {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxThemeZipBytes)
		var err error
		data, err = readThemeDataLimited(c.Request.Body)
		if err != nil || len(data) == 0 {
			api.RespondError(c, http.StatusBadRequest, "请选择要上传的主题文件")
			return
		}
	}

	tempFile, err := createUploadedThemeTempZip(data)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存文件失败", err)
		return
	}
	defer os.Remove(tempFile)

	// 检查文件扩展名（这里假定上传的就是zip）
	if !strings.HasSuffix(strings.ToLower(tempFile), ".zip") {
		api.RespondError(c, http.StatusBadRequest, "只支持ZIP格式的主题文件")
		return
	}

	// 解压ZIP文件并验证
	themeInfo, err := extractAndValidateTheme(tempFile)
	if err != nil {
		// 主题校验错误是用户可见的业务反馈（如"主题配置文件 wait-theme.json 不存在"），
		// 与 upload.go 的 ValidateBackupArchive 例外同类，不脱敏。
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	api.RespondSuccessMessage(c, "主题上传成功", themeInfo)
}

// ListThemes 列出所有主题
func ListThemes(c *gin.Context) {
	dataDir := "./data/theme"

	// 确保主题目录存在
	if _, err := os.Stat(dataDir); os.IsNotExist(err) {
		api.RespondSuccess(c, []models.Theme{})
		return
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "读取主题目录失败", err)
		return
	}

	var themes []models.Theme
	defaultTheme, err := public.PublicFS.ReadFile("defaultTheme/wait-theme.json")
	if err == nil {
		dt := models.Theme{}
		err := json.Unmarshal(defaultTheme, &dt)
		if err == nil {
			themes = append(themes, dt)
		}

	}
	for _, entry := range entries {
		if entry.IsDir() {
			themeConfigPath := filepath.Join(dataDir, entry.Name(), "wait-theme.json")
			if themeInfo, err := loadThemeConfig(themeConfigPath); err == nil {
				themes = append(themes, themeInfo)
			}
		}
	}

	api.RespondSuccess(c, themes)
}

// DeleteTheme 删除主题
func DeleteTheme(c *gin.Context) {
	var req struct {
		Short string `json:"short" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "参数错误", err)
		return
	}

	if req.Short == "default" {
		api.RespondError(c, http.StatusBadRequest, "默认主题不能删除")
		return
	}

	// short 直接参与 os.RemoveAll 的路径构造，必须走与安装路径同一套白名单
	// （只允许 [A-Za-z0-9_-]），否则 "../.." 会被 filepath.Join 规整成 "."，
	// 导致递归删除整个工作目录（含 ./data 里的 SQLite 库）。review-2026-07-26 P0-1
	if !isValidThemeShort(req.Short) {
		api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
		return
	}

	themeDir, err := resolveThemeDir(req.Short)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
		return
	}

	// 检查主题是否存在
	if _, err := os.Stat(themeDir); os.IsNotExist(err) {
		api.RespondError(c, http.StatusNotFound, "主题不存在")
		return
	}

	// 删除主题目录
	if err := os.RemoveAll(themeDir); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "删除主题失败", err)
		return
	}

	api.RespondSuccessMessage(c, "主题删除成功", nil)
}

// SetTheme 设置主题
func SetTheme(c *gin.Context) {
	// 同时支持 POST JSON body 和 query 参数
	var themeName string
	if c.Request.Method == "POST" {
		var req struct {
			Theme string `json:"theme"`
		}
		if err := c.ShouldBindJSON(&req); err == nil && req.Theme != "" {
			themeName = req.Theme
		}
	}
	if themeName == "" {
		themeName = c.Query("theme")
	}
	if themeName == "" {
		api.RespondError(c, http.StatusBadRequest, "主题名称不能为空")
		return
	}

	// 如果不是default主题，检查主题是否存在
	if themeName != "default" {
		// themeName 同样来自用户输入并参与路径拼接，走与删除路径一致的校验。
		// review-2026-07-26 P0-1
		if !isValidThemeShort(themeName) {
			api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
			return
		}

		themeDir, err := resolveThemeDir(themeName)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
			return
		}
		themeConfigPath := filepath.Join(themeDir, "wait-theme.json")

		if _, err := os.Stat(themeConfigPath); os.IsNotExist(err) {
			api.RespondError(c, http.StatusNotFound, "主题不存在")
			return
		}
	}

	if err := config.Set("theme", themeName); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "更新主题设置失败", err)
		return
	}

	api.RespondSuccessMessage(c, "主题设置成功", gin.H{"theme": themeName})
}

// extractAndValidateTheme 解压并验证主题
func extractAndValidateTheme(zipPath string) (models.Theme, error) {
	var themeInfo models.Theme

	// 打开ZIP文件
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return themeInfo, fmt.Errorf("无法打开ZIP文件: %v", err)
	}
	defer r.Close()
	if err := validateThemeArchiveMetadata(r.File); err != nil {
		return themeInfo, err
	}

	// 查找wait-theme.json文件
	var themeConfigFile *zip.File
	for _, f := range r.File {
		if f.Name == "wait-theme.json" {
			themeConfigFile = f
			break
		}
	}

	if themeConfigFile == nil {
		return themeInfo, fmt.Errorf("主题配置文件 wait-theme.json 不存在")
	}

	// 读取主题配置时同时限制 header 声明值和实际读取量，防止压缩条目撒谎。
	configData, err := readThemeConfigFile(themeConfigFile)
	if err != nil {
		return themeInfo, err
	}

	if err := json.Unmarshal(configData, &themeInfo); err != nil {
		return themeInfo, fmt.Errorf("主题配置格式错误: %v", err)
	}

	// 验证必填字段
	if themeInfo.Name == "" || themeInfo.Short == "" {
		return themeInfo, fmt.Errorf("主题配置缺少必填字段（name、short）")
	}

	// 验证Short字段格式（只允许字母、数字、下划线、连字符）
	if !isValidThemeShort(themeInfo.Short) {
		return themeInfo, fmt.Errorf("主题short字段格式无效，只允许字母、数字、下划线和连字符")
	}

	// 创建主题目录（先解压到唯一临时目录，验证成功后原子替换，避免并发上传冲突或旧主题丢失）
	// review-2026-11-30 P2-2: use os.MkdirTemp instead of fixed themeDir+".tmp".
	if err := os.MkdirAll(themeRootDir, 0o755); err != nil {
		return themeInfo, fmt.Errorf("创建主题根目录失败: %v", err)
	}
	themeDir := filepath.Join(themeRootDir, themeInfo.Short)
	themeTmpDir, err := os.MkdirTemp(themeRootDir, "."+themeInfo.Short+".tmp-*")
	if err != nil {
		return themeInfo, fmt.Errorf("创建主题临时目录失败: %v", err)
	}
	defer os.RemoveAll(themeTmpDir)

	if err := extractThemeArchiveEntries(r.File, themeTmpDir); err != nil {
		return themeInfo, err
	}

	// 解压成功，原子替换：删除旧目录，重命名临时目录
	if _, err := os.Stat(themeDir); err == nil {
		if err := os.RemoveAll(themeDir); err != nil {
			return themeInfo, fmt.Errorf("删除原有主题失败: %v", err)
		}
	}
	if err := os.Rename(themeTmpDir, themeDir); err != nil {
		return themeInfo, fmt.Errorf("安装主题失败: %v", err)
	}

	return themeInfo, nil
}

// 解压炸弹防护（review-2026-07-26 P1-6）。
//
// 上传接口允许 100MB 压缩包，而 DEFLATE 对零字节能做到约 1000:1 ——
// 一个合法的 wait-theme.json 加一个巨型条目就能膨胀到 ~100GB 写进 ./data/theme/<short>.tmp/。
// 磁盘写满会让同在 ./data 下的 SQLite 每次写入都 SQLITE_FULL，等于整站瘫痪；
// 而清理 .tmp 目录的 os.RemoveAll 要等 io.Copy 返回之后才执行。
// import 路径（管理员粘一个 URL）让这件事可以从远端触发。
// 这三个上限与 dbcore.unzipToDirWithLimits 的做法一致。
const (
	maxThemeArchiveEntries   = 2000
	maxThemeEntryBytes       = 32 << 20  // 单个文件 32MB
	maxThemeTotalExtractSize = 256 << 20 // 全部条目合计 256MB
	maxThemeConfigBytes      = 1 << 20   // wait-theme.json 1MB
	maxThemeCompressionRatio = 100       // 解压后/压缩后最大 100:1
)

func validateThemeArchiveMetadata(files []*zip.File) error {
	if len(files) > maxThemeArchiveEntries {
		return fmt.Errorf("主题压缩包条目过多: %d > %d", len(files), maxThemeArchiveEntries)
	}

	var totalUncompressed uint64
	const maxUint64 = ^uint64(0)
	for _, f := range files {
		if f == nil || f.FileInfo().IsDir() {
			continue
		}
		uncompressed := f.UncompressedSize64
		if uncompressed > maxThemeEntryBytes {
			return fmt.Errorf("主题文件 %s 解压后过大: %d > %d 字节", f.Name, uncompressed, int64(maxThemeEntryBytes))
		}
		if uncompressed > uint64(maxThemeTotalExtractSize)-totalUncompressed {
			return fmt.Errorf("主题压缩包解压总大小超过 %d 字节", int64(maxThemeTotalExtractSize))
		}
		if uncompressed > 0 {
			compressed := f.CompressedSize64
			if compressed == 0 || (compressed <= maxUint64/uint64(maxThemeCompressionRatio) &&
				uncompressed > compressed*uint64(maxThemeCompressionRatio)) {
				return fmt.Errorf("主题文件 %s 压缩比过高（超过 %d:1）", f.Name, maxThemeCompressionRatio)
			}
		}
		totalUncompressed += uncompressed
	}
	return nil
}

func readThemeConfigFile(file *zip.File) ([]byte, error) {
	if file == nil {
		return nil, fmt.Errorf("主题配置文件不存在")
	}
	if file.UncompressedSize64 > maxThemeConfigBytes {
		return nil, fmt.Errorf("主题配置文件过大: %d > %d 字节", file.UncompressedSize64, int64(maxThemeConfigBytes))
	}
	rc, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("无法读取主题配置文件: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxThemeConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取主题配置失败: %v", err)
	}
	if len(data) > maxThemeConfigBytes {
		return nil, fmt.Errorf("主题配置文件超过 %d 字节", maxThemeConfigBytes)
	}
	return data, nil
}

func extractThemeArchiveEntries(files []*zip.File, dstDir string) error {
	rootReal, err := filepath.EvalSymlinks(dstDir)
	if err != nil {
		return fmt.Errorf("解析主题目录失败: %v", err)
	}

	if err := validateThemeArchiveMetadata(files); err != nil {
		return err
	}

	var totalExtracted int64

	for _, f := range files {
		relPath, err := sanitizeThemeArchivePath(f.Name)
		if err != nil {
			return err
		}
		if relPath == "" {
			continue
		}

		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("主题压缩包包含不安全的符号链接: %s", f.Name)
		}

		path, err := safeThemeArchivePath(dstDir, rootReal, relPath, f.FileInfo().IsDir())
		if err != nil {
			return err
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0o755); err != nil {
				return fmt.Errorf("创建目录失败: %v", err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %v", err)
		}
		if err := ensureThemePathWithinRoot(rootReal, filepath.Dir(path)); err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("打开压缩文件失败: %v", err)
		}

		fileMode := mode.Perm()
		if fileMode == 0 {
			fileMode = 0o644
		}
		outFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
		if err != nil {
			rc.Close()
			return fmt.Errorf("创建文件失败: %v", err)
		}

		// 多读 1 字节：写满上限说明声明的 UncompressedSize64 在撒谎。
		remainingTotal := maxThemeTotalExtractSize - totalExtracted
		entryLimit := int64(maxThemeEntryBytes)
		if remainingTotal < entryLimit {
			entryLimit = remainingTotal
		}
		written, err := io.Copy(outFile, io.LimitReader(rc, entryLimit+1))
		outFile.Close()
		rc.Close()

		if err != nil {
			return fmt.Errorf("解压文件失败: %v", err)
		}
		if written > entryLimit {
			return fmt.Errorf("主题压缩包解压后超出上限（单文件 %d 字节 / 合计 %d 字节）",
				int64(maxThemeEntryBytes), int64(maxThemeTotalExtractSize))
		}
		totalExtracted += written
	}
	return nil
}

func sanitizeThemeArchivePath(name string) (string, error) {
	cleanName := filepath.Clean(name)
	if cleanName == "." || cleanName == "" {
		return "", nil
	}
	if filepath.IsAbs(cleanName) {
		return "", fmt.Errorf("主题压缩包包含非法绝对路径: %s", name)
	}
	if cleanName == ".." || strings.HasPrefix(cleanName, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("主题压缩包包含非法路径: %s", name)
	}
	return cleanName, nil
}

func safeThemeArchivePath(rootDir, rootReal, relPath string, isDir bool) (string, error) {
	targetPath := filepath.Join(rootDir, relPath)
	if err := ensureThemePathWithinRoot(rootReal, filepath.Dir(targetPath)); err != nil {
		return "", err
	}
	if err := rejectThemeSymlinkTarget(rootReal, targetPath, isDir); err != nil {
		return "", err
	}
	return targetPath, nil
}

func ensureThemePathWithinRoot(rootReal, path string) error {
	checkPath := path
	for {
		info, err := os.Lstat(checkPath)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("主题压缩包试图写入符号链接路径: %s", checkPath)
			}
			break
		}
		if !os.IsNotExist(err) {
			return fmt.Errorf("检查主题路径失败: %v", err)
		}
		parent := filepath.Dir(checkPath)
		if parent == checkPath {
			break
		}
		checkPath = parent
	}

	resolvedPath, err := filepath.EvalSymlinks(checkPath)
	if err != nil {
		return fmt.Errorf("解析主题路径失败: %v", err)
	}
	if resolvedPath != rootReal && !strings.HasPrefix(resolvedPath, rootReal+string(os.PathSeparator)) {
		return fmt.Errorf("主题压缩包试图写出目标目录: %s", path)
	}
	return nil
}

func rejectThemeSymlinkTarget(rootReal, targetPath string, requireDir bool) error {
	info, err := os.Lstat(targetPath)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("主题压缩包试图覆盖符号链接: %s", targetPath)
		}
		if requireDir && !info.IsDir() {
			return fmt.Errorf("主题压缩包目录与现有文件冲突: %s", targetPath)
		}
		return ensureThemePathWithinRoot(rootReal, targetPath)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("检查主题目标路径失败: %v", err)
	}
	return nil
}

// loadThemeConfig 加载主题配置
func loadThemeConfig(configPath string) (models.Theme, error) {
	var themeInfo models.Theme

	data, err := os.ReadFile(configPath)
	if err != nil {
		return themeInfo, err
	}

	if err := json.Unmarshal(data, &themeInfo); err != nil {
		return themeInfo, err
	}

	return themeInfo, nil
}

// isValidThemeShort 验证主题short字段格式
// themeRootDir 是所有主题目录的唯一根，任何由用户输入拼出的主题路径都必须落在它之下。
const themeRootDir = "./data/theme"

// resolveThemeDir 把 short 解析成绝对路径，并复验它确实位于 themeRootDir 之下。
// 这是 isValidThemeShort 之外的第二道防线：即便白名单将来被放宽，路径穿越也不会
// 逃出主题根目录。review-2026-07-26 P0-1
func resolveThemeDir(short string) (string, error) {
	root, err := filepath.Abs(themeRootDir)
	if err != nil {
		return "", fmt.Errorf("解析主题根目录失败: %w", err)
	}

	dir, err := filepath.Abs(filepath.Join(root, short))
	if err != nil {
		return "", fmt.Errorf("解析主题目录失败: %w", err)
	}

	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return "", fmt.Errorf("解析主题目录失败: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("主题目录越界: %s", short)
	}

	return dir, nil
}

func isValidThemeShort(short string) bool {
	if short == "" || short == "default" {
		return false
	}

	for _, r := range short {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}

	return true
}

func validateThemeRemoteURL(rawURL string) (*url.URL, error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %v", err)
	}
	switch parsedURL.Scheme {
	case "https":
		return parsedURL, nil
	case "http":
		if allowInsecureThemeImport() {
			return parsedURL, nil
		}
		return nil, fmt.Errorf("only https theme URLs are allowed; set %s=true only for local development", insecureThemeImportEnv)
	default:
		return nil, fmt.Errorf("only https theme URLs are allowed")
	}
}

func resolveThemeDownloadURL(rawURL string) (string, error) {
	if _, err := validateThemeRemoteURL(rawURL); err != nil {
		return "", err
	}
	if isGitHub, owner, repo := isGitHubRepoURL(rawURL); isGitHub {
		return getGitHubReleaseDownloadURL(owner, repo)
	}
	return rawURL, nil
}

// downloadThemeFromURL 从 URL 下载主题文件，并禁止访问内网/本机地址。
// review-2026-11-30 P2-2: delegate IP filtering and dial-time SSRF protection to httpguard
// and disable env HTTP proxies.
func downloadThemeFromURL(rawURL string) ([]byte, error) {
	parsedURL, err := validateThemeRemoteURL(rawURL)
	if err != nil {
		return nil, err
	}

	client := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       httpguard.PublicOnlyDialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if _, err := validateThemeRemoteURL(req.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}

	resp, err := client.Get(parsedURL.String())
	if err != nil {
		return nil, fmt.Errorf("下载主题文件失败: %v", err)
	}
	defer resp.Body.Close()

	// 检查响应状态码
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载主题文件失败，HTTP状态码: %d", resp.StatusCode)
	}
	if resp.ContentLength > maxThemeZipBytes {
		return nil, fmt.Errorf("主题文件不能超过 %dMB", maxThemeZipBytes>>20)
	}

	// 读取响应内容
	data, err := readThemeDataLimited(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取主题文件内容失败: %v", err)
	}

	// 检查文件大小
	if len(data) == 0 {
		return nil, errors.New("下载的主题文件为空")
	}

	return data, nil
}

// getGitHubReleaseDownloadURL 从GitHub API获取最新release的下载链接
func getGitHubReleaseDownloadURL(owner, repo string) (string, error) {
	// review-2026-11-30 P2-2: strictly validate GitHub owner/repo path segments to prevent path injection.
	if !isValidGitHubIdent(owner) || !isValidGitHubIdent(repo) {
		return "", errors.New("GitHub仓库所有者或仓库名称格式不合法")
	}

	// 构建GitHub API URL
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", url.PathEscape(owner), url.PathEscape(repo))

	// 发送HTTP GET请求（走 httpguard 防 SSRF）
	httpClient := httpguard.NewSafeClient(30 * time.Second)
	resp, err := httpClient.Get(apiURL)
	if err != nil {
		return "", fmt.Errorf("获取GitHub release信息失败: %v", err)
	}
	defer resp.Body.Close()

	// 检查响应状态码
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("获取GitHub release信息失败，HTTP状态码: %d", resp.StatusCode)
	}

	// 解析JSON响应（review-2026-11-30 P2-2: cap GitHub API body read）
	var releaseInfo struct {
		Assets []struct {
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}

	limitedBody, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubAPIBodyBytes+1))
	if err != nil {
		return "", fmt.Errorf("读取GitHub API响应失败: %v", err)
	}
	if int64(len(limitedBody)) > maxGitHubAPIBodyBytes {
		return "", errors.New("GitHub API响应体过大")
	}
	if err := json.Unmarshal(limitedBody, &releaseInfo); err != nil {
		return "", fmt.Errorf("解析GitHub API响应失败: %v", err)
	}

	// 检查是否有可下载的资源
	if len(releaseInfo.Assets) == 0 {
		return "", errors.New("GitHub release中没有可下载的资源")
	}

	return releaseInfo.Assets[0].BrowserDownloadURL, nil
}

// isGitHubRepoURL 检查URL是否是GitHub仓库地址
// 支持的格式:
// - https://github.com/owner/repo
// - https://github.com/owner/repo.git
// - https://www.github.com/owner/repo
// - http://github.com/owner/repo
// 返回:
//   - 是否是GitHub仓库URL
//   - 仓库所有者
//   - 仓库名称
func isGitHubRepoURL(urlStr string) (bool, string, string) {
	if urlStr == "" {
		return false, "", ""
	}

	// 检查URL是否包含github.com
	if !strings.Contains(strings.ToLower(urlStr), "github.com") {
		return false, "", ""
	}

	// 解析URL
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return false, "", ""
	}

	// 检查主机名是否是github.com或www.github.com
	hostname := strings.ToLower(parsedURL.Host)
	if hostname != "github.com" && hostname != "www.github.com" {
		return false, "", ""
	}

	// 解析路径部分，提取owner和repo
	// 路径格式应该是 /owner/repo 或 /owner/repo.git
	path := strings.TrimPrefix(parsedURL.Path, "/")
	parts := strings.Split(path, "/")

	if len(parts) < 2 {
		return false, "", ""
	}

	owner := parts[0]
	repo := parts[1]

	// 如果repo以.git结尾，去掉这个后缀
	repo = strings.TrimSuffix(repo, ".git")

	return true, owner, repo
}

// UpdateTheme 更新主题
// 支持四种更新方式：
// 1. 使用主题原有URL下载更新
// 2. 提供新的直接下载URL进行更新
// 3. 提供GitHub仓库信息，从最新release下载更新
// 4. 如果主题URL是GitHub仓库地址，自动获取最新release
func UpdateTheme(c *gin.Context) {
	var req struct {
		Short    string `json:"short" binding:"required"` // 主题短名称
		URL      string `json:"url"`                      // 新的URL地址（可选）
		GitOwner string `json:"git_owner"`                // GitHub仓库所有者（可选）
		GitRepo  string `json:"git_repo"`                 // GitHub仓库名称（可选）
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "参数错误", err)
		return
	}

	// 检查主题是否存在
	// req.Short 参与目标目录构造，且后续会向该目录写入解压结果。
	// review-2026-07-26 P0-1
	if !isValidThemeShort(req.Short) {
		api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
		return
	}

	themeDir, err := resolveThemeDir(req.Short)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
		return
	}
	themeConfigPath := filepath.Join(themeDir, "wait-theme.json")

	if _, err := os.Stat(themeConfigPath); os.IsNotExist(err) {
		api.RespondError(c, http.StatusNotFound, "主题不存在")
		return
	}

	// 加载现有主题配置
	themeInfo, err := loadThemeConfig(themeConfigPath)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "读取主题配置失败", err)
		return
	}

	// 方式1和方式4: 尝试从原始URL下载主题
	// 如果原始URL是GitHub仓库地址，则自动获取最新release
	var themeData []byte
	// 不保存下载链接，更新后由主题覆盖
	//var downloadURL string
	// var err2 error

	if themeInfo.URL != "" {
		// 检查原始URL是否是GitHub仓库地址
		// 例如: https://github.com/owner/repo
		isGitHub, _, _ := isGitHubRepoURL(themeInfo.URL)
		if isGitHub {
			// 方式4: 如果原始URL是GitHub仓库地址，自动获取最新release
			// 这是本次需求的核心功能：当主题文件中现有的url地址如果是github仓库的路径，则直接引用该url地址去下载最新的release
			resolvedURL, err := resolveThemeDownloadURL(themeInfo.URL)
			if err == nil {
				themeData, _ = downloadThemeFromURL(resolvedURL)
			}
		} else {
			// 原始URL不是GitHub仓库地址，直接尝试下载（方式1）
			resolvedURL, err := resolveThemeDownloadURL(themeInfo.URL)
			if err == nil {
				themeData, _ = downloadThemeFromURL(resolvedURL)
			}
		}
	}

	// 如果原始URL下载失败，尝试其他方式下载
	if len(themeData) == 0 {
		// 方式3: 如果提供了GitHub仓库信息，尝试从GitHub最新release下载
		// 这种方式允许用户只需提供owner和repo信息，系统会自动获取最新release的下载链接
		if req.GitOwner != "" && req.GitRepo != "" {
			// 从GitHub API获取下载链接
			// 相当于: DOWNLOAD_URL=$(curl -s https://api.github.com/repos/owner/repo/releases/latest | jq -r ".assets[0].browser_download_url")
			gitHubURL, err := getGitHubReleaseDownloadURL(req.GitOwner, req.GitRepo)
			if err != nil {
				api.RespondErrorInternal(c, http.StatusBadRequest, "从GitHub获取下载链接失败", err)
				return
			}

			// 使用获取到的链接下载主题
			themeData, err = downloadThemeFromURL(gitHubURL)
			if err != nil {
				api.RespondErrorInternal(c, http.StatusBadRequest, "从GitHub下载主题失败", err)
				return
			}
			// 保存下载链接，稍后更新到主题配置中
			// downloadURL = gitHubURL
		} else if req.URL != "" {
			// 方式2: 如果提供了新URL，尝试从新URL下载
			resolvedURL, err := resolveThemeDownloadURL(req.URL)
			if err != nil {
				api.RespondErrorInternal(c, http.StatusBadRequest, "从新URL下载主题失败", err)
				return
			}
			themeData, err = downloadThemeFromURL(resolvedURL)
			if err != nil {
				api.RespondErrorInternal(c, http.StatusBadRequest, "从新URL下载主题失败", err)
				return
			}
		}
	}

	// 如果没有成功下载主题数据
	if len(themeData) == 0 {
		api.RespondError(c, http.StatusBadRequest, "无法下载主题，请提供有效的URL或GitHub仓库信息")
		return
	}

	// 到这里，我们已经成功获取了主题数据，可能是通过以下四种方式之一：
	// 1. 原始URL直接下载
	// 2. 原始URL是GitHub仓库，自动获取最新release下载
	// 3. 用户提供的新URL下载
	// 4. 用户提供的GitHub仓库信息，获取最新release下载

	// 临时文件名
	tempThemeFile, err := os.CreateTemp("", "downloaded_theme-*.zip")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "创建临时文件失败", err)
		return
	}
	tempFile := tempThemeFile.Name()
	if _, err := tempThemeFile.Write(themeData); err != nil {
		tempThemeFile.Close()
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存文件失败", err)
		return
	}
	if err := tempThemeFile.Close(); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存文件失败", err)
		return
	}
	defer os.Remove(tempFile)

	// review-2026-11-30 P2-2: ensure the downloaded archive targets the requested theme
	// short before extracting, so updating theme A cannot silently overwrite theme B.
	peekedTheme, err := peekThemeFromZip(tempFile)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	if peekedTheme.Short != req.Short {
		api.RespondError(c, http.StatusBadRequest, "主题包中的 short 与待更新主题不一致")
		return
	}

	// 解压ZIP文件并验证
	updatedThemeInfo, err := extractAndValidateTheme(tempFile)
	if err != nil {
		// 主题校验错误是用户可见的业务反馈（如"主题配置文件 wait-theme.json 不存在"），
		// 与 upload.go 的 ValidateBackupArchive 例外同类，不脱敏。
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	// 如果下载URL与原始URL不同，更新主题配置中的URL
	// if downloadURL != themeInfo.URL {
	// 	updatedThemeInfo.URL = downloadURL

	// 	// 更新主题配置文件
	// 	updatedConfigPath := filepath.Join("./data/theme", updatedThemeInfo.Short, "wait-theme.json")
	// 	updatedConfigData, err := json.MarshalIndent(updatedThemeInfo, "", "  ")
	// 	if err != nil {
	// 		api.RespondErrorInternal(c, http.StatusInternalServerError, "生成主题配置失败", err)
	// 		return
	// 	}

	// 	if err := os.WriteFile(updatedConfigPath, updatedConfigData, 0644); err != nil {
	// 		api.RespondErrorInternal(c, http.StatusInternalServerError, "更新主题配置文件失败", err)
	// 		return
	// 	}
	// }

	api.RespondSuccessMessage(c, "主题更新成功", updatedThemeInfo)
}

// peekThemeFromZip 仅从ZIP文件中读取wait-theme.json并解析主题信息
// 不执行解压安装，用于preview模式
func peekThemeFromZip(zipPath string) (models.Theme, error) {
	var themeInfo models.Theme

	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return themeInfo, fmt.Errorf("无法打开ZIP文件: %v", err)
	}
	defer r.Close()
	if err := validateThemeArchiveMetadata(r.File); err != nil {
		return themeInfo, err
	}

	var themeConfigFile *zip.File
	for _, f := range r.File {
		if f.Name == "wait-theme.json" {
			themeConfigFile = f
			break
		}
	}

	if themeConfigFile == nil {
		return themeInfo, fmt.Errorf("主题配置文件 wait-theme.json 不存在，不是合法的主题包")
	}

	configData, err := readThemeConfigFile(themeConfigFile)
	if err != nil {
		return themeInfo, err
	}

	if err := json.Unmarshal(configData, &themeInfo); err != nil {
		return themeInfo, fmt.Errorf("主题配置格式错误: %v", err)
	}

	if themeInfo.Name == "" || themeInfo.Short == "" {
		return themeInfo, fmt.Errorf("主题配置缺少必填字段（name、short）")
	}

	if !isValidThemeShort(themeInfo.Short) {
		return themeInfo, fmt.Errorf("主题short字段格式无效，只允许字母、数字、下划线和连字符")
	}

	return themeInfo, nil
}

// ImportTheme 导入远程主题
// 支持preview查询参数：preview=true时仅返回主题信息，否则下载安装
// 请求body: {"url": "https://..."}
// URL支持GitHub仓库地址（自动取latest release）和直接ZIP下载链接
func ImportTheme(c *gin.Context) {
	var req struct {
		URL string `json:"url" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "参数错误", err)
		return
	}

	// 解析下载链接
	downloadURL, err := resolveThemeDownloadURL(req.URL)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "下载主题失败", err)
		return
	}

	// 下载主题ZIP
	themeData, err := downloadThemeFromURL(downloadURL)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "下载主题失败", err)
		return
	}

	// 保存到临时文件
	tempThemeFile, err := os.CreateTemp("", "import_theme-*.zip")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "创建临时文件失败", err)
		return
	}
	tempFile := tempThemeFile.Name()
	if _, err := tempThemeFile.Write(themeData); err != nil {
		tempThemeFile.Close()
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存文件失败", err)
		return
	}
	if err := tempThemeFile.Close(); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存文件失败", err)
		return
	}
	defer os.Remove(tempFile)

	// preview模式：仅解析并返回主题信息
	preview := c.Query("preview")
	if preview == "true" {
		themeInfo, err := peekThemeFromZip(tempFile)
		if err != nil {
			// 主题校验错误是用户可见的业务反馈（如"主题配置文件 wait-theme.json 不存在"），
			// 与 upload.go 的 ValidateBackupArchive 例外同类，不脱敏。
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}

		// 检查是否已存在同名主题
		exists := false
		themeDir := filepath.Join("./data/theme", themeInfo.Short)
		if _, err := os.Stat(themeDir); err == nil {
			exists = true
		}

		api.RespondSuccess(c, gin.H{
			"theme":  themeInfo,
			"exists": exists,
		})
		return
	}

	// 安装模式：检查是否存在同名主题
	// 先peek一下获取short名称用于检测冲突
	themeInfo, err := peekThemeFromZip(tempFile)
	if err != nil {
		// 主题校验错误是用户可见的业务反馈（如"主题配置文件 wait-theme.json 不存在"），
		// 与 upload.go 的 ValidateBackupArchive 例外同类，不脱敏。
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	overwritten := false
	themeDir := filepath.Join("./data/theme", themeInfo.Short)
	if _, err := os.Stat(themeDir); err == nil {
		overwritten = true
	}

	// 解压安装
	installedTheme, err := extractAndValidateTheme(tempFile)
	if err != nil {
		// 主题校验错误是用户可见的业务反馈（如"主题配置文件 wait-theme.json 不存在"），
		// 与 upload.go 的 ValidateBackupArchive 例外同类，不脱敏。
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	msg := "主题导入成功"
	if overwritten {
		msg = "主题导入成功（已覆盖同名主题）"
	}

	api.RespondSuccessMessage(c, msg, installedTheme)
}

func UpdateThemeSettings(c *gin.Context) {
	theme := c.Query("theme")
	if theme == "" {
		api.RespondError(c, http.StatusBadRequest, "主题名称不能为空")
		return
	}
	// review-2026-11-30 P2-2: validate theme short identifier and handle DB save errors.
	if theme != "default" && !isValidThemeShort(theme) {
		api.RespondError(c, http.StatusBadRequest, "主题标识不合法")
		return
	}

	var req map[string]any

	err := c.ShouldBindJSON(&req)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "参数错误", err)
		return
	}
	db := dbcore.GetDBInstance()

	data, err := json.Marshal(&req)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "生成主题配置失败", err)
		return
	}

	var themeCfg models.ThemeConfiguration
	if err := db.Where("short = ?", theme).
		Assign(models.ThemeConfiguration{Short: theme, Data: string(data)}).
		FirstOrCreate(&themeCfg).Error; err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "保存主题配置失败", err)
		return
	}
	api.RespondSuccess(c, nil)
}
