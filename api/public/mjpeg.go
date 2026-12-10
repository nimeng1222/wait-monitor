package public

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"github.com/wait/wait/api"
	"image"
	"image/color"
	"image/jpeg"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api/jsonRpc"
	"github.com/wait/wait/api/publicnode"
	conf "github.com/wait/wait/config"
	"github.com/wait/wait/utils/streamlimit"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// 字体方案（review-2026-10-05）：构建期内嵌，运行时零网络、零落盘。
//
// 旧实现在首次访问 /api/mjpeg_live 时从外部域名运行时下载字体 ZIP、解压并写入
// ./data/font.ttf——一个未认证端点在运行时引入了任意外部取件点（目标内容可变、无
// 哈希校验，属于供应链问题）和一处隐性磁盘写入，在 systemd ProtectSystem=strict 等
// 只读文件系统部署下还会直接失败。
//
// 改为 go:embed 内嵌全量 MiSans-Normal.ttf（8.2MB，低于 ~15MB 阈值）：
//   - 不子集化的原因：位置列渲染的是用户内容（任意汉字），子集化必然产生缺字豆腐块；
//     8.2MB 的一次性二进制增量是可接受的代价。
//   - 字形与旧方案完全一致（同一份字体文件），渲染布局不受影响。
//   - 字体来源、哈希与升级流程见同目录 fonts/README.md。
//
// 回退行为：内嵌字体解析失败（只在二进制本身损坏时才可能发生）时，fontReady 保持
// false，renderFrame 回退到 basicfont（仅 ASCII）渲染完整状态表并在页脚显示警告，
// 端点继续可用、不返回 503——字体构建损坏属于构建期缺陷，由
// TestEmbeddedFontInitializes 在 CI 拦截，运行期 503 没有额外收益。
// 该回退路径由 mjpeg_font_test.go 覆盖。
//
//go:embed fonts/MiSans-Normal.ttf
var embeddedFont []byte

const (
	// 渲染参数
	imageWidth      = 1280
	headerHeight    = 60
	rowHeight       = 36
	footerHeight    = 50
	padding         = 20
	progressBarW    = 60
	progressBarH    = 16
	fontSize        = 14
	titleFontSize   = 24
	footerFontSize  = 12
	refreshInterval = 2 * time.Second
)

// 语言包
type langPack struct {
	Server         string
	Network        string
	Online         string
	Location       string
	Virtualization string
	Load           string
	Traffic        string
	Speed          string
	CPU            string
	Memory         string
	Disk           string
	Price          string
	Remaining      string
	Offline        string
	Days           string
	Hours          string
	Minutes        string
	Year           string
	YearPlus       string
	Month          string
	Quarter        string
	HalfYear       string
	Free           string
	FreeOneTime    string
	LongTerm       string
	Expired        string
	LastUpdate     string
	PoweredBy      string
}

var langEN = langPack{
	Server:         "Server",
	Network:        "Network",
	Online:         "Uptime",
	Location:       "Loc",
	Virtualization: "Virt",
	Load:           "Load",
	Traffic:        "Traffic",
	Speed:          "Speed",
	CPU:            "CPU",
	Memory:         "Mem",
	Disk:           "Disk",
	Price:          "Price",
	Remaining:      "Expire",
	Offline:        "Offline",
	Days:           "d",
	Hours:          "h",
	Minutes:        "m",
	Year:           "y",
	YearPlus:       "y+",
	Month:          "mo",
	Quarter:        "q",
	HalfYear:       "6mo",
	Free:           "Free",
	FreeOneTime:    "Free/Once",
	LongTerm:       "Long-term",
	Expired:        "Expired",
	LastUpdate:     "Last Update: ",
	PoweredBy:      "Powered by wait",
}

var langZH = langPack{
	Server:         "服务器",
	Network:        "网络",
	Online:         "在线",
	Location:       "位置",
	Virtualization: "虚拟化",
	Load:           "负载",
	Traffic:        "流量",
	Speed:          "网速",
	CPU:            "CPU",
	Memory:         "内存",
	Disk:           "磁盘",
	Price:          "价格",
	Remaining:      "剩余",
	Offline:        "离线",
	Days:           "天",
	Hours:          "时",
	Minutes:        "分",
	Year:           "年",
	YearPlus:       "年+",
	Month:          "月",
	Quarter:        "季",
	HalfYear:       "半年",
	Free:           "免费",
	FreeOneTime:    "免费/一次性",
	LongTerm:       "长期",
	Expired:        "已过期",
	LastUpdate:     "最后更新：",
	PoweredBy:      "Powered by wait",
}

func getLangPack(lang string) langPack {
	switch normalizeLang(lang) {
	case langKeyZH:
		return langZH
	default:
		return langEN
	}
}

const (
	langKeyZH = "zh"
	langKeyEN = "en"

	// tz_offset 的单位是小时（formatTimeWithOffset 里 offset*3600），
	// 真实世界的 UTC 偏移落在 [-12, +14]。
	minTZOffsetHours = -12
	maxTZOffsetHours = 14

	// 同时在线的 MJPEG 流上限。每条流各自持有一个 goroutine + 2s ticker，
	// 且这是未认证端点，必须有硬上限。review-2026-07-26 P0-2 / review-2026-12-10 M-M8
	maxConcurrentMjpegStreams      = 16
	maxConcurrentMjpegStreamsPerIP = 2
	maxAdminMjpegStreams           = 8
	maxAdminMjpegStreamsPerIP      = 4
	maxMjpegRenderRows             = 200 // review-2026-12-10 M-M8: bound RGBA canvas memory

	// 单条流的最长存活时间与单帧写超时。两者共同保证并发名额一定会被回收：
	// 没有它们，一个不读数据的客户端就能永久占住一个名额。review-2026-07-26 复审
	maxMjpegStreamDuration  = 30 * time.Minute
	mjpegFrameWriteDeadline = 10 * time.Second
)

// normalizeLang 把任意用户输入折叠成有限的语言标识集合。
// 这个返回值会进入帧缓存的 key，所以它的取值域必须是有限的——否则
// 攻击者只要每次换一个 ?lang= 就能让 2 秒帧缓存永远 miss，强制服务端
// 反复做整帧 1280px JPEG 渲染。review-2026-07-26 P0-2
func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "zh_cn", "zh-cn", "zh":
		return langKeyZH
	default:
		return langKeyEN
	}
}

// normalizeTZOffset 解析并钳制 tz_offset。超出真实偏移范围或无法解析的输入
// 一律退化为 nil（服务端本地时区），使 tzKey 的取值域同样有限。
func normalizeTZOffset(raw string) *int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	offset, err := strconv.Atoi(raw)
	if err != nil {
		return nil
	}
	if offset < minTZOffsetHours || offset > maxTZOffsetHours {
		return nil
	}
	return &offset
}

// review-2026-12-10 M-M8: enforce per-IP MJPEG stream limits for guests and
// reserve dedicated admin slots so anonymous viewers cannot starve admins.
var (
	publicMjpegQuota = streamlimit.New(streamlimit.Limits{
		Window:               time.Minute,
		MaxConnectionsGlobal: maxConcurrentMjpegStreams,
		MaxConnectionsPerKey: maxConcurrentMjpegStreamsPerIP,
	})
	adminMjpegQuota = streamlimit.New(streamlimit.Limits{
		Window:               time.Minute,
		MaxConnectionsGlobal: maxAdminMjpegStreams,
		MaxConnectionsPerKey: maxAdminMjpegStreamsPerIP,
	})
)

var (
	// review-2026-11-30 P1-1: store the immutable parsed *opentype.Font instead of
	// shared font.Face instances (opentype.Face mutates internal buffers during
	// Glyph/Bounds calls and is not safe for concurrent use across goroutines).
	parsedFont *opentype.Font
	fontReady  bool
	fontError  error
	fontMutex  sync.RWMutex
	fontOnce   sync.Once

	// 基础字体（内嵌字体解析失败时的回退渲染，仅 ASCII）
	basicFace = basicfont.Face7x13

	// MJPEG frame cache to avoid redundant rendering for concurrent viewers.
	// Key: lang:tzOffset:fontReady
	frameCache            = make(map[string]frameCacheEntry)
	frameCacheMu          sync.RWMutex // RLock for reads, Lock for writes
	frameCacheTTLDuration = 2 * time.Second
)

type frameCacheEntry struct {
	data      []byte
	createdAt time.Time
}

type cacheRenderMutex struct {
	mu sync.Mutex
	// refs 记录有多少个 goroutine 已经从 map 里取到这个指针、正在用或即将用它。
	// 由 cacheKeysMu 保护，不是 mu。review-2026-07-27 复审
	refs int
}

var (
	// Per-key mutex to ensure only one goroutine renders a given key at a time.
	cacheRenderMu = make(map[string]*cacheRenderMutex)
	cacheKeysMu   sync.RWMutex
)

// initFont 初始化字体（只执行一次，同步解析内嵌字体）
func initFont() {
	fontOnce.Do(loadEmbeddedFont)
}

// loadEmbeddedFont 解析内嵌字体并构建渲染用的 face。只被 fontOnce 调用一次。
func loadEmbeddedFont() {
	fontMutex.Lock()
	defer fontMutex.Unlock()

	if err := loadFontFromBytes(embeddedFont); err != nil {
		fontError = err
		fmt.Printf("[MJPEG] %v\n", err)
		return
	}
	fontReady = true
	fontError = nil
	fmt.Printf("[MJPEG] Embedded font loaded successfully\n")
}

// loadFontFromBytes 从内存解析 TTF 并构建两种字号的 face（14px 正文 / 24px 标题）。
// 独立的包级函数是可测试接缝：mjpeg_font_test.go 用畸形字节验证「解析失败 →
// 明确错误、不 panic、全局字体状态不被污染」。
//
// recover 防护（review-2026-10-05）：x/image/sfnt 对部分畸形输入在返回 error 之外
// 仍存在 panic 路径；这是未认证端点，字体解析绝不能把 panic 漏成进程崩溃。
// 解析全部成功后才写入包级 face 变量，失败路径不产生半初始化状态。
func loadFontFromBytes(data []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic while parsing embedded font (corrupted build?): %v", r)
		}
	}()

	f, err := opentype.Parse(data)
	if err != nil {
		return fmt.Errorf("failed to parse embedded font: %w", err)
	}

	// 验证字体可以构造所需的两种字号 face，然后立即释放；每次渲染独立创建 face，
	// 避免跨 goroutine 并发复用有状态的 *opentype.Face（review-2026-11-30 P1-1）。
	face, err := opentype.NewFace(f, &opentype.FaceOptions{
		Size:    fontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return fmt.Errorf("failed to create font face: %w", err)
	}
	_ = face.Close()

	boldFace, err := opentype.NewFace(f, &opentype.FaceOptions{
		Size:    titleFontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return fmt.Errorf("failed to create title font face: %w", err)
	}
	_ = boldFace.Close()

	parsedFont = f
	return nil
}

// newRenderFontFaces 为单次渲染创建独立的 normal/bold face。
// opentype.Font 解析后只读，可并发安全地创建多个 Face；每个 Face 内部持有可变缓冲，
// 不得在并发渲染间共享。review-2026-11-30 P1-1
func newRenderFontFaces(f *opentype.Font) (normalFace font.Face, boldFace font.Face, cleanup func(), err error) {
	if f == nil {
		return nil, nil, func() {}, fmt.Errorf("font not loaded")
	}
	normalFace, err = opentype.NewFace(f, &opentype.FaceOptions{
		Size:    fontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, nil, func() {}, err
	}
	boldFace, err = opentype.NewFace(f, &opentype.FaceOptions{
		Size:    titleFontSize,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		_ = normalFace.Close()
		return nil, nil, func() {}, err
	}
	return normalFace, boldFace, func() {
		_ = normalFace.Close()
		_ = boldFace.Close()
	}, nil
}

// MjpegLiveHandler 处理 MJPEG 流请求
func MjpegLiveHandler(c *gin.Context) {
	// 未认证的长连接端点：先按 IP + 全局占坑再干活，管理员使用独立配额池防止饥饿。
	// review-2026-07-26 P0-2 / review-2026-12-10 M-M8
	authScope := "guest"
	quotaPool := publicMjpegQuota
	if api.GetRole(c) == api.RoleAdmin {
		authScope = "admin"
		quotaPool = adminMjpegQuota
	}
	lease, admitted := quotaPool.Acquire(c.ClientIP())
	if !admitted {
		c.Header("Retry-After", "5")
		c.String(http.StatusServiceUnavailable, "too many concurrent streams")
		return
	}
	defer lease.Release()

	initFont()

	// 获取参数。两者都会进入帧缓存 key，所以必须先归一化到有限取值域。
	lang := normalizeLang(c.DefaultQuery("lang", langKeyEN))
	tzOffset := normalizeTZOffset(c.DefaultQuery("tz_offset", ""))

	c.Header("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	// 每条流都必须有硬性的生命周期上限。
	//
	// 光有并发数上限不够：这是未认证端点，一个不读 socket 的客户端会让帧写入
	// 阻塞在 ResponseWriter 上，占着的名额永远不释放 —— 16 个 slow-loris 连接就能
	// 让所有人永久拿到 503。写超时负责单帧不卡死，最大时长负责名额一定会回收。
	// review-2026-07-26 复审
	ctx, cancel := context.WithTimeout(c.Request.Context(), maxMjpegStreamDuration)
	defer cancel()
	authorized, releaseAuthorization := api.NewStreamAuthorization(c, cancel)
	defer releaseAuthorization()
	if !authorized() {
		return
	}

	// 单帧写超时：底层连接不接收时，写调用必须返回错误而不是无限期阻塞。
	rc := http.NewResponseController(c.Writer)

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	// 立即发送第一帧
	if !writeFrameWithDeadlineScoped(rc, c.Writer, ctx, authScope, lang, tzOffset) {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !authorized() {
				return
			}
			if !writeFrameWithDeadlineScoped(rc, c.Writer, ctx, authScope, lang, tzOffset) {
				return
			}
		}
	}
}

// writeFrameWithDeadline 写一帧，写失败即结束这条流（返回 false），从而释放并发名额。
//
// 帧内容**先备好再设截止时间**。原实现在写出之前就开始计时，而渲染包含等待共享
// 渲染锁 —— 于是这个"写超时"实际计的是"渲染 + 排队 + 写"，一次慢渲染就能把一个
// 连接正常的观看者判死。review-2026-07-27 low
func writeFrameWithDeadline(rc *http.ResponseController, w http.ResponseWriter, ctx context.Context, lang string, tzOffset *int) bool {
	return writeFrameWithDeadlineScoped(rc, w, ctx, "guest", lang, tzOffset)
}

func writeFrameWithDeadlineScoped(rc *http.ResponseController, w http.ResponseWriter, ctx context.Context, authScope, lang string, tzOffset *int) bool {
	data, ok := renderFrameBytesScoped(ctx, authScope, lang, tzOffset)
	if !ok {
		return false
	}
	// SetWriteDeadline 在某些 ResponseWriter 包装下不被支持，此时退化为无超时行为
	// （仍受 maxMjpegStreamDuration 兜底），不应因此中断服务。
	_ = rc.SetWriteDeadline(time.Now().Add(mjpegFrameWriteDeadline))
	if err := writeMJPEGFrame(w, data); err != nil {
		return false
	}
	if err := rc.Flush(); err != nil {
		return false
	}
	return ctx.Err() == nil
}

// renderFrameBytes 返回可以直接写出的一帧 JPEG。
//
// 它与写操作分离，是为了让共享渲染锁 renderMu 在**任何客户端 I/O 之前**就释放：
// 原实现 defer Unlock 一直持有到 writeMJPEGFrame 结束，于是一个不读 socket 的客户端
// 会在自己那 10 秒写超时里一直占着渲染锁，同一 cacheKey 上的其他观看者全部排队等待，
// 而它们的写超时早已开始计时 —— 一个坏客户端连带拖死其他人。review-2026-07-27 low
func renderFrameBytes(ctx context.Context, lang string, tzOffset *int) ([]byte, bool) {
	return renderFrameBytesScoped(ctx, "guest", lang, tzOffset)
}

func mjpegFrameCacheKey(authScope, lang string, tzOffset *int, fontReadyNow bool) string {
	scope := "guest"
	if authScope == "admin" {
		scope = "admin"
	}
	tzKey := "none"
	if tzOffset != nil {
		tzKey = fmt.Sprintf("%d", *tzOffset)
	}
	return fmt.Sprintf("%s:%s:%s:%t", scope, lang, tzKey, fontReadyNow)
}

func renderFrameBytesScoped(ctx context.Context, authScope, lang string, tzOffset *int) ([]byte, bool) {
	// Build cache key from authScope + lang + tzOffset + fontReady state
	// review-2026-12-10 M-M8: scope key by authScope ("admin" vs "guest") so
	// admin and guest cache entries stay strictly isolated.
	fontMutex.RLock()
	fontReadyNow := fontReady
	fontMutex.RUnlock()

	cacheKey := mjpegFrameCacheKey(authScope, lang, tzOffset, fontReadyNow)

	// Fast path: check cache
	frameCacheMu.RLock()
	entry, found := frameCache[cacheKey]
	frameCacheMu.RUnlock()

	now := time.Now()
	if found && now.Sub(entry.createdAt) < frameCacheTTLDuration {
		// Cache hit: no lock, no render.
		return entry.data, true
	}

	// Cache miss or expired: acquire per-key lock to avoid duplicate rendering
	// 取指针与 refs++ 必须在同一个 cacheKeysMu 临界区里完成。
	//
	// review-2026-07-27 复审：下面的清理逻辑原来用 TryLock 判断"有没有人在用"，
	// 但存在一个窗口 —— 本 goroutine 已经拿到指针、还没来得及 renderMu.mu.Lock()，
	// 此时 TryLock 会成功，key 被删掉；随后本 goroutine 锁的是一把已经从 map 里摘掉的
	// 互斥量，而下一个 goroutine 会为同一个 cacheKey 新建一把 —— 两者同时渲染同一帧，
	// 正好破坏这个 map 存在的唯一目的。改用引用计数：refs>0 就不删。
	cacheKeysMu.Lock()
	renderMu, exists := cacheRenderMu[cacheKey]
	if !exists {
		renderMu = &cacheRenderMutex{}
		cacheRenderMu[cacheKey] = renderMu
	}
	renderMu.refs++
	cacheKeysMu.Unlock()

	defer func() {
		cacheKeysMu.Lock()
		renderMu.refs--
		cacheKeysMu.Unlock()
	}()

	renderMu.mu.Lock()
	defer renderMu.mu.Unlock()

	// Double-check cache after acquiring lock (another goroutine might have rendered)
	frameCacheMu.RLock()
	entry, found = frameCache[cacheKey]
	frameCacheMu.RUnlock()
	if found && now.Sub(entry.createdAt) < frameCacheTTLDuration {
		return entry.data, true
	}

	// Render and encode
	img := renderFrame(ctx, lang, tzOffset)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, false
	}
	jpegData := make([]byte, buf.Len())
	copy(jpegData, buf.Bytes())

	// Update cache
	// createdAt 用**渲染完成后**的时间，而不是进函数时抓的 now：慢渲染会让条目一出生
	// 就已经消耗掉一部分 TTL，极端情况下（渲染耗时超过 TTL）缓存直接等于没有。
	// 下面的过期清理仍用 now，那是"清理发起时刻"，语义正确。review-2026-07-27 复审
	renderedAt := time.Now()
	frameCacheMu.Lock()
	frameCache[cacheKey] = frameCacheEntry{data: jpegData, createdAt: renderedAt}
	// Prune stale entries
	for k, v := range frameCache {
		if now.Sub(v.createdAt) >= frameCacheTTLDuration {
			delete(frameCache, k)
		}
	}
	// review-2026-11-30 P1-1: snapshot live cache keys while holding frameCacheMu
	// so pruning cacheRenderMu below never reads frameCache without synchronization.
	liveKeys := make(map[string]struct{}, len(frameCache))
	for k := range frameCache {
		liveKeys[k] = struct{}{}
	}
	frameCacheMu.Unlock()

	// 顺带清理 cacheRenderMu（review-P2 #42）：原实现只清 frameCache，
	// cacheRenderMu 只增不删，每个新 tz_offset 都会留下一个 *cacheRenderMutex。
	// 这里在 frameCache 清理后，去掉 cacheRenderMu 里 frameCache 快照中已不存在、
	// 且当前没有任何 goroutine 持有其指针（refs == 0）的 key。
	// refs 与本循环都在 cacheKeysMu 下，所以"判断为 0"和"删除"之间没有窗口。
	cacheKeysMu.Lock()
	for k, mu := range cacheRenderMu {
		if _, ok := liveKeys[k]; ok {
			continue
		}
		if mu == nil || mu.refs == 0 {
			delete(cacheRenderMu, k)
		}
	}
	cacheKeysMu.Unlock()

	return jpegData, true
}

func writeMJPEGFrame(w http.ResponseWriter, data []byte) error {
	// review-2026-12-10 M-M8: check write errors so disconnected viewers terminate promptly.
	if _, err := fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(data)); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "\r\n"); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func renderFrame(ctx context.Context, lang string, tzOffset *int) *image.RGBA {
	fontMutex.RLock()
	ready := fontReady
	ferr := fontError
	fontMutex.RUnlock()

	if !ready {
		// 内嵌字体解析失败的回退路径（见 embeddedFont 处的方案说明）：
		// 用 basicfont 渲染完整状态表，端点保持可用。
		return renderStatusTableWithBasicFont(ctx, lang, tzOffset, ferr)
	}

	return renderStatusTable(ctx, lang, tzOffset, ferr)
}

// renderError 渲染节点数据获取失败时的通用错误图（使用基础字体）。
// review-2026-12-10 M-M8: never render raw upstream/DB error strings onto public JPEG frames.
func renderError(err error) *image.RGBA {
	if err != nil {
		log.Printf("[MJPEG] failed to load node status: %v", err)
	}
	width := 800
	height := 250
	img := image.NewRGBA(image.Rect(0, 0, width, height))

	fillRect(img, 0, 0, width, height, color.White)

	y := 60
	drawCenteredStringBasic(img, "Preparing MJPEG Stream...", width/2, y, color.Black)

	if err != nil {
		y += 40
		drawCenteredStringBasic(img, "Status Unavailable", width/2, y, color.RGBA{200, 0, 0, 255})
		y += 30
		drawCenteredStringBasic(img, "Unable to load status data right now", width/2, y, color.RGBA{150, 0, 0, 255})
		y += 35
		drawCenteredStringBasic(img, "Please check server logs", width/2, y, color.Gray{100})
	}

	return img
}

// NodeInfo 节点信息结构
type NodeInfo struct {
	UUID           string
	Region         string
	Virtualization string
	Price          float64
	BillingCycle   int
	Currency       string
	ExpiredAt      time.Time
	AutoRenewal    bool
	Hidden         bool
	Weight         int
	MemTotal       int64
	DiskTotal      int64
}

// NodeStatus 节点状态结构
type NodeStatus struct {
	Online       bool
	Uptime       int64
	Load         float32
	CPU          float32
	Ram          int64
	RamTotal     int64
	Disk         int64
	DiskTotal    int64
	NetTotalUp   int64
	NetTotalDown int64
	NetIn        int64
	NetOut       int64
}

// renderStatusTable 渲染状态表格
func renderStatusTable(ctx context.Context, lang string, tzOffset *int, fontErr error) *image.RGBA {
	lp := getLangPack(lang)

	// 获取节点数据
	nodes, statuses, fetchErr := fetchNodeData(ctx)
	if fetchErr != nil {
		return renderError(fetchErr)
	}

	// 过滤隐藏节点并排序（weight 小号在前）
	var visibleNodes []NodeInfo
	for _, n := range nodes {
		if !n.Hidden {
			visibleNodes = append(visibleNodes, n)
		}
	}
	sort.Slice(visibleNodes, func(i, j int) bool {
		if visibleNodes[i].Weight != visibleNodes[j].Weight {
			return visibleNodes[i].Weight < visibleNodes[j].Weight
		}
		return visibleNodes[i].UUID < visibleNodes[j].UUID
	})

	// 计算图像高度（review-2026-12-10 M-M8: cap rendered rows to bound RGBA memory）
	if len(visibleNodes) > maxMjpegRenderRows {
		visibleNodes = visibleNodes[:maxMjpegRenderRows]
	}
	numRows := len(visibleNodes)
	if numRows == 0 {
		numRows = 1
	}
	height := headerHeight + rowHeight + numRows*rowHeight + footerHeight + padding*2

	img := image.NewRGBA(image.Rect(0, 0, imageWidth, height))
	fillRect(img, 0, 0, imageWidth, height, color.White)

	y := padding

	// 标题
	siteName, _ := conf.GetAs[string](conf.SitenameKey, "wait")
	fontMutex.RLock()
	baseFont := parsedFont
	fontMutex.RUnlock()

	// review-2026-11-30 P1-1: per-render font faces eliminate data races on
	// opentype.Face's internal glyph/rasterizer buffers.
	normalFace, boldFace, closeFaces, faceErr := newRenderFontFaces(baseFont)
	if faceErr != nil {
		return renderStatusTableWithBasicFont(ctx, lang, tzOffset, faceErr)
	}
	defer closeFaces()

	drawString(img, siteName, padding+5, y+titleFontSize, color.Black, boldFace)
	y += headerHeight

	// 表头
	headers := []string{lp.Server, lp.Network, lp.Online, lp.Location, lp.Virtualization, lp.Load, lp.Traffic, lp.Speed, lp.CPU, lp.Memory, lp.Disk, lp.Price, lp.Remaining}
	colWidths := []int{130, 70, 55, 60, 90, 50, 140, 140, 70, 70, 70, 110, 80}

	// 绘制表头背景
	fillRect(img, padding, y, imageWidth-padding*2, rowHeight, color.RGBA{245, 245, 245, 255})

	x := padding + 5
	for i, h := range headers {
		drawString(img, h, x, y+rowHeight/2+fontSize/3, color.RGBA{100, 100, 100, 255}, normalFace)
		x += colWidths[i]
	}
	y += rowHeight

	// 数据行
	for idx, node := range visibleNodes {
		// 交替背景色
		if idx%2 == 1 {
			fillRect(img, padding, y, imageWidth-padding*2, rowHeight, color.RGBA{250, 250, 250, 255})
		}

		status, hasStatus := statuses[node.UUID]
		x = padding + 5
		textY := y + rowHeight/2 + fontSize/3

		// 服务器名
		// 公开 DTO 不再携带 name，节点名兜底为 uuid 短形式（review-2026-10-05）。
		drawString(img, truncateString(nodeDisplayName(node.UUID), 14), x, textY, color.Black, normalFace)
		x += colWidths[0]

		// 网络
		// 公开 DTO 不再携带 IP，网络类型无法判定，画中性占位（review-2026-10-05）。
		drawString(img, "-", x, textY, color.Black, normalFace)
		x += colWidths[1]

		// 在线时间
		if hasStatus && status.Online {
			uptime := formatUptimeL(status.Uptime, lp)
			drawString(img, uptime, x, textY, color.RGBA{0, 150, 0, 255}, normalFace)
		} else {
			drawString(img, lp.Offline, x, textY, color.RGBA{200, 0, 0, 255}, normalFace)
		}
		x += colWidths[2]

		// 位置
		drawString(img, getRegionShort(node.Region), x, textY, color.Black, normalFace)
		x += colWidths[3]

		// 虚拟化
		drawString(img, truncateString(node.Virtualization, 12), x, textY, color.Black, normalFace)
		x += colWidths[4]

		if hasStatus && status.Online {
			// 负载
			drawString(img, fmt.Sprintf("%.2f", status.Load), x, textY, color.Black, normalFace)
			x += colWidths[5]

			// 流量
			traffic := fmt.Sprintf("↑%s/↓%s", formatBytes(status.NetTotalUp), formatBytes(status.NetTotalDown))
			drawString(img, traffic, x, textY, color.Black, normalFace)
			x += colWidths[6]

			// 网速
			speed := fmt.Sprintf("↑%s/↓%s", formatBytes(status.NetOut), formatBytes(status.NetIn))
			drawString(img, speed, x, textY, color.Black, normalFace)
			x += colWidths[7]

			// CPU 进度条
			drawProgressBar(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, float64(status.CPU), normalFace)
			x += colWidths[8]

			// 内存进度条
			memPct := 0.0
			if status.RamTotal > 0 {
				memPct = float64(status.Ram) / float64(status.RamTotal) * 100
			}
			drawProgressBar(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, memPct, normalFace)
			x += colWidths[9]

			// 磁盘进度条
			diskPct := 0.0
			if status.DiskTotal > 0 {
				diskPct = float64(status.Disk) / float64(status.DiskTotal) * 100
			}
			drawProgressBar(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, diskPct, normalFace)
			x += colWidths[10]
		} else {
			// 离线状态显示 -
			for i := 5; i < 11; i++ {
				drawString(img, "-", x, textY, color.Gray{150}, normalFace)
				x += colWidths[i]
			}
		}

		// 价格
		priceStr := formatPriceL(node.Price, node.BillingCycle, node.Currency, lp)
		drawString(img, priceStr, x, textY, color.Black, normalFace)
		x += colWidths[11]

		// 剩余时间
		remainStr := formatRemainingL(node.ExpiredAt, node.AutoRenewal, lp)
		drawString(img, remainStr, x, textY, color.Black, normalFace)

		y += rowHeight
	}

	// 页脚
	y += 10
	now := formatTimeWithOffset(time.Now(), tzOffset)
	drawCenteredString(img, lp.LastUpdate+now, imageWidth/2, y+footerFontSize, color.Gray{100}, normalFace)

	y += 25
	drawCenteredString(img, lp.PoweredBy, imageWidth/2, y+footerFontSize, color.Gray{150}, normalFace)

	// 如果字体加载失败，显示警告
	if fontErr != nil {
		y += 20
		drawCenteredString(img, "Warning: Failed to load custom font", imageWidth/2, y+footerFontSize, color.RGBA{200, 100, 0, 255}, normalFace)
	}

	return img
}

// renderStatusTableWithBasicFont 使用基础字体渲染状态表格。
// 这是内嵌字体解析失败时的回退路径（仅 ASCII；见 embeddedFont 处的方案说明）。
// 布局与字段与 renderStatusTable 一致，仅在页脚追加字体警告。
func renderStatusTableWithBasicFont(ctx context.Context, lang string, tzOffset *int, fontErr error) *image.RGBA {
	lp := getLangPack("en") // 基础字体只支持英文

	// 获取节点数据
	nodes, statuses, fetchErr := fetchNodeData(ctx)
	if fetchErr != nil {
		return renderError(fetchErr)
	}

	// 过滤隐藏节点并排序（weight 小号在前）
	var visibleNodes []NodeInfo
	for _, n := range nodes {
		if !n.Hidden {
			visibleNodes = append(visibleNodes, n)
		}
	}
	sort.Slice(visibleNodes, func(i, j int) bool {
		if visibleNodes[i].Weight != visibleNodes[j].Weight {
			return visibleNodes[i].Weight < visibleNodes[j].Weight
		}
		return visibleNodes[i].UUID < visibleNodes[j].UUID
	})

	// 计算图像高度（review-2026-12-10 M-M8: cap rendered rows to bound RGBA memory）
	if len(visibleNodes) > maxMjpegRenderRows {
		visibleNodes = visibleNodes[:maxMjpegRenderRows]
	}
	numRows := len(visibleNodes)
	if numRows == 0 {
		numRows = 1
	}
	height := headerHeight + rowHeight + numRows*rowHeight + footerHeight + padding*2 + 30

	img := image.NewRGBA(image.Rect(0, 0, imageWidth, height))
	fillRect(img, 0, 0, imageWidth, height, color.White)

	y := padding

	// 标题
	siteName, _ := conf.GetAs[string](conf.SitenameKey, "wait")

	drawStringBasic(img, siteName, padding+5, y+titleFontSize, color.Black)
	y += headerHeight

	// 表头
	headers := []string{lp.Server, lp.Network, lp.Online, lp.Location, lp.Virtualization, lp.Load, lp.Traffic, lp.Speed, lp.CPU, lp.Memory, lp.Disk, lp.Price, lp.Remaining}
	colWidths := []int{130, 50, 55, 60, 70, 50, 120, 110, 70, 70, 70, 110, 80}

	// 绘制表头背景
	fillRect(img, padding, y, imageWidth-padding*2, rowHeight, color.RGBA{245, 245, 245, 255})

	x := padding + 5
	for i, h := range headers {
		drawStringBasic(img, h, x, y+rowHeight/2+fontSize/3, color.RGBA{100, 100, 100, 255})
		x += colWidths[i]
	}
	y += rowHeight

	// 数据行
	for idx, node := range visibleNodes {
		// 交替背景色
		if idx%2 == 1 {
			fillRect(img, padding, y, imageWidth-padding*2, rowHeight, color.RGBA{250, 250, 250, 255})
		}

		status, hasStatus := statuses[node.UUID]
		x = padding + 5
		textY := y + rowHeight/2 + fontSize/3

		// 服务器名
		// 公开 DTO 不再携带 name，节点名兜底为 uuid 短形式（review-2026-10-05）。
		drawStringBasic(img, truncateString(nodeDisplayName(node.UUID), 14), x, textY, color.Black)
		x += colWidths[0]

		// 网络
		// 公开 DTO 不再携带 IP，网络类型无法判定，画中性占位（review-2026-10-05）。
		drawStringBasic(img, "-", x, textY, color.Black)
		x += colWidths[1]

		// 在线时间
		if hasStatus && status.Online {
			uptime := formatUptimeL(status.Uptime, lp)
			drawStringBasic(img, uptime, x, textY, color.RGBA{0, 150, 0, 255})
		} else {
			drawStringBasic(img, lp.Offline, x, textY, color.RGBA{200, 0, 0, 255})
		}
		x += colWidths[2]

		// 位置
		drawStringBasic(img, getRegionShort(node.Region), x, textY, color.Black)
		x += colWidths[3]

		// 虚拟化
		drawStringBasic(img, truncateString(node.Virtualization, 8), x, textY, color.Black)
		x += colWidths[4]

		if hasStatus && status.Online {
			// 负载
			drawStringBasic(img, fmt.Sprintf("%.2f", status.Load), x, textY, color.Black)
			x += colWidths[5]

			// 流量
			traffic := fmt.Sprintf("u%s/d%s", formatBytes(status.NetTotalUp), formatBytes(status.NetTotalDown))
			drawStringBasic(img, traffic, x, textY, color.Black)
			x += colWidths[6]

			// 网速
			speed := fmt.Sprintf("u%s/d%s", formatBytes(status.NetOut), formatBytes(status.NetIn))
			drawStringBasic(img, speed, x, textY, color.Black)
			x += colWidths[7]

			// CPU 进度条
			drawProgressBarBasic(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, float64(status.CPU))
			x += colWidths[8]

			// 内存进度条
			memPct := 0.0
			if status.RamTotal > 0 {
				memPct = float64(status.Ram) / float64(status.RamTotal) * 100
			}
			drawProgressBarBasic(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, memPct)
			x += colWidths[9]

			// 磁盘进度条
			diskPct := 0.0
			if status.DiskTotal > 0 {
				diskPct = float64(status.Disk) / float64(status.DiskTotal) * 100
			}
			drawProgressBarBasic(img, x, y+(rowHeight-progressBarH)/2, progressBarW, progressBarH, diskPct)
			x += colWidths[10]
		} else {
			// 离线状态显示 -
			for i := 5; i < 11; i++ {
				drawStringBasic(img, "-", x, textY, color.Gray{150})
				x += colWidths[i]
			}
		}

		// 价格
		priceStr := formatPriceL(node.Price, node.BillingCycle, node.Currency, lp)
		drawStringBasic(img, priceStr, x, textY, color.Black)
		x += colWidths[11]

		// 剩余时间
		remainStr := formatRemainingL(node.ExpiredAt, node.AutoRenewal, lp)
		drawStringBasic(img, remainStr, x, textY, color.Black)

		y += rowHeight
	}

	// 页脚
	y += 10
	now := formatTimeWithOffset(time.Now(), tzOffset)
	drawCenteredStringBasic(img, lp.LastUpdate+now, imageWidth/2, y+footerFontSize, color.Gray{100})

	y += 25
	drawCenteredStringBasic(img, lp.PoweredBy, imageWidth/2, y+footerFontSize, color.Gray{150})

	// 显示字体加载失败警告
	y += 20
	drawCenteredStringBasic(img, "Warning: font unavailable, rendering with built-in ASCII font", imageWidth/2, y+footerFontSize, color.RGBA{200, 100, 0, 255})

	return img
}

// fetchNodeData 获取节点数据（guest 权限，走 jsonRpc 同进程直调）。
//
// OnInternalRequest 最终由 utils/rpc/invoke.go 的 CallWithContext 在进程内直接执行
// 已注册 handler，不经 JSON 序列化，Result 的 Go 类型由 handler 返回值固定：
//   - common:getNodes (guest)     → map[string]publicnode.Node（白名单 DTO）
//   - common:getNodesLatestStatus → map[string]jsonRpc.RecordLike
//
// 旧实现里面向 map[string]interface{} 与 reflect 的兼容分支是 DTO 化之前残留的
// 死路径（同进程直调永远拿不到 JSON 反序列化的结果），已删除（review-2026-10-05）。
// 若未来 handler 返回类型变化，类型断言会安全地得到空集合（渲染空表），不会 panic。
func fetchNodeData(ctx context.Context) ([]NodeInfo, map[string]NodeStatus, error) {
	nodes := make([]NodeInfo, 0)
	statuses := make(map[string]NodeStatus)

	// 调用 common:getNodes (通过 api_rpc 进行权限控制)
	nodesResp := jsonRpc.OnInternalRequest(ctx, "guest", "common:getNodes", nil)
	if nodesResp != nil && nodesResp.Error != nil {
		// RPC 错误（包括私有站点拒绝访问）
		return nodes, statuses, fmt.Errorf("%v", nodesResp.Error.Message)
	}
	if nodesResp != nil && nodesResp.Result != nil {
		// guest 路径固定返回 map[string]publicnode.Node（白名单 DTO，
		// 无 name/ipv4/ipv6，review-2026-10-05）。
		if nodesMap, ok := nodesResp.Result.(map[string]publicnode.Node); ok {
			for _, n := range nodesMap {
				nodes = append(nodes, NodeInfo{
					UUID:           n.UUID,
					Region:         n.Region,
					Virtualization: n.Virtualization,
					Price:          n.Price,
					BillingCycle:   n.BillingCycle,
					Currency:       n.Currency,
					ExpiredAt:      n.ExpiredAt.ToTime(),
					AutoRenewal:    n.AutoRenewal,
					Hidden:         n.Hidden,
					Weight:         n.Weight,
					MemTotal:       n.MemTotal,
					DiskTotal:      n.DiskTotal,
				})
			}
		}
	}

	// 调用 common:getNodesLatestStatus (通过 api_rpc 进行权限控制)
	statusResp := jsonRpc.OnInternalRequest(ctx, "guest", "common:getNodesLatestStatus", nil)
	if statusResp != nil && statusResp.Error != nil {
		// RPC 错误，返回错误以便在图片中显示
		return nodes, statuses, fmt.Errorf("%v", statusResp.Error.Message)
	}
	if statusResp != nil && statusResp.Result != nil {
		if statusMap, ok := statusResp.Result.(map[string]jsonRpc.RecordLike); ok {
			for uuid, rl := range statusMap {
				statuses[uuid] = NodeStatus{
					Online:       rl.Online,
					Uptime:       rl.Uptime,
					Load:         rl.Load,
					CPU:          rl.Cpu,
					Ram:          rl.Ram,
					RamTotal:     rl.RamTotal,
					Disk:         rl.Disk,
					DiskTotal:    rl.DiskTotal,
					NetTotalUp:   rl.NetTotalUp,
					NetTotalDown: rl.NetTotalDown,
					NetIn:        rl.NetIn,
					NetOut:       rl.NetOut,
				}
			}
		}
	}
	return nodes, statuses, nil
}

// 绘图辅助函数

func fillRect(img *image.RGBA, x, y, w, h int, c color.Color) {
	for dy := 0; dy < h; dy++ {
		for dx := 0; dx < w; dx++ {
			img.Set(x+dx, y+dy, c)
		}
	}
}

func drawProgressBar(img *image.RGBA, x, y, w, h int, pct float64, face font.Face) {
	// 背景
	fillRect(img, x, y, w, h, color.RGBA{230, 230, 230, 255})

	// 选择颜色
	var barColor color.RGBA
	if pct < 50 {
		barColor = color.RGBA{76, 175, 80, 255} // 绿色
	} else if pct < 80 {
		barColor = color.RGBA{255, 193, 7, 255} // 黄色
	} else {
		barColor = color.RGBA{244, 67, 54, 255} // 红色
	}

	// 进度
	fillW := int(float64(w) * pct / 100)
	if fillW > w {
		fillW = w
	}
	if fillW > 0 {
		fillRect(img, x, y, fillW, h, barColor)
	}

	// 百分比文字
	text := fmt.Sprintf("%.1f%%", pct)
	if face != nil {
		// 计算文字宽度并居中
		bounds, _ := font.BoundString(face, text)
		textW := (bounds.Max.X - bounds.Min.X).Ceil()
		textX := x + (w-textW)/2
		textY := y + h/2 + 4
		drawString(img, text, textX, textY, color.Black, face)
	}
}

func drawProgressBarBasic(img *image.RGBA, x, y, w, h int, pct float64) {
	// 背景
	fillRect(img, x, y, w, h, color.RGBA{230, 230, 230, 255})

	// 选择颜色
	var barColor color.RGBA
	if pct < 50 {
		barColor = color.RGBA{76, 175, 80, 255} // 绿色
	} else if pct < 80 {
		barColor = color.RGBA{255, 193, 7, 255} // 黄色
	} else {
		barColor = color.RGBA{244, 67, 54, 255} // 红色
	}

	// 进度
	fillW := int(float64(w) * pct / 100)
	if fillW > w {
		fillW = w
	}
	if fillW > 0 {
		fillRect(img, x, y, fillW, h, barColor)
	}

	// 百分比文字（使用基础字体）
	text := fmt.Sprintf("%.0f%%", pct)
	bounds, _ := font.BoundString(basicFace, text)
	textW := (bounds.Max.X - bounds.Min.X).Ceil()
	textX := x + (w-textW)/2
	textY := y + h/2 + 4
	drawStringBasic(img, text, textX, textY, color.Black)
}

func drawString(img *image.RGBA, s string, x, y int, c color.Color, face font.Face) {
	if face == nil {
		// 备用渲染（无字体时）
		drawStringBasic(img, s, x, y, c)
		return
	}

	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(c),
		Face: face,
		Dot:  fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)},
	}
	d.DrawString(s)
}

func drawCenteredString(img *image.RGBA, s string, centerX, y int, c color.Color, face font.Face) {
	if face == nil {
		// 备用渲染
		drawCenteredStringBasic(img, s, centerX, y, c)
		return
	}

	bounds, _ := font.BoundString(face, s)
	textW := (bounds.Max.X - bounds.Min.X).Ceil()
	x := centerX - textW/2

	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(c),
		Face: face,
		Dot:  fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)},
	}
	d.DrawString(s)
}

// drawStringBasic 使用基础字体渲染字符串
func drawStringBasic(img *image.RGBA, s string, x, y int, c color.Color) {
	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(c),
		Face: basicFace,
		Dot:  fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)},
	}
	d.DrawString(s)
}

// drawCenteredStringBasic 使用基础字体居中渲染字符串
func drawCenteredStringBasic(img *image.RGBA, s string, centerX, y int, c color.Color) {
	bounds, _ := font.BoundString(basicFace, s)
	textW := (bounds.Max.X - bounds.Min.X).Ceil()
	x := centerX - textW/2

	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(c),
		Face: basicFace,
		Dot:  fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)},
	}
	d.DrawString(s)
}

// 格式化辅助函数

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%dB", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	val := float64(b) / float64(div)
	units := []string{"K", "M", "G", "T", "P"}
	if exp >= len(units) {
		exp = len(units) - 1
	}
	if val >= 100 {
		return fmt.Sprintf("%.0f%s", val, units[exp])
	} else if val >= 10 {
		return fmt.Sprintf("%.1f%s", val, units[exp])
	}
	return fmt.Sprintf("%.2f%s", val, units[exp])
}

func formatUptimeL(seconds int64, lp langPack) string {
	days := seconds / 86400
	if days > 0 {
		return fmt.Sprintf("%d%s", days, lp.Days)
	}
	hours := seconds / 3600
	if hours > 0 {
		return fmt.Sprintf("%d%s", hours, lp.Hours)
	}
	minutes := seconds / 60
	return fmt.Sprintf("%d%s", minutes, lp.Minutes)
}

func formatPriceL(price float64, cycle int, currency string, lp langPack) string {
	if price < 0 {
		return lp.FreeOneTime
	}
	if price == 0 {
		return lp.Free
	}

	if currency == "" {
		currency = "$"
	}

	var cycleStr string
	switch cycle {
	case 30:
		cycleStr = lp.Month
	case 90:
		cycleStr = lp.Quarter
	case 180:
		cycleStr = lp.HalfYear
	case 360, 365:
		cycleStr = lp.Year
	case -1:
		cycleStr = lp.Year
	default:
		if cycle > 0 {
			cycleStr = fmt.Sprintf("%d%s", cycle, lp.Days)
		} else {
			cycleStr = lp.Year
		}
	}

	// 如果是整数，不显示小数点
	if price == float64(int(price)) {
		return fmt.Sprintf("%s%d/%s", currency, int(price), cycleStr)
	}
	return fmt.Sprintf("%s%.2f/%s", currency, price, cycleStr)
}

func formatRemainingL(expiredAt time.Time, autoRenewal bool, lp langPack) string {
	if autoRenewal {
		return lp.LongTerm
	}

	now := time.Now()
	if expiredAt.IsZero() || expiredAt.Year() > 2200 {
		return lp.LongTerm
	}

	diff := expiredAt.Sub(now)
	if diff <= 0 {
		return lp.Expired
	}

	days := int(diff.Hours() / 24)
	if days > 365 {
		years := days / 365
		return fmt.Sprintf("%d%s", years, lp.YearPlus)
	}
	return fmt.Sprintf("%d%s", days, lp.Days)
}

// nodeDisplayName 返回公开图里可展示的节点标识：公开 DTO 不再携带 name，
// 用 uuid 前 8 位短形式兜底，与前端 HomeNodeCard/HomeNodeTable 的兜底语义一致
// （review-2026-10-05）。
func nodeDisplayName(uuid string) string {
	if len(uuid) > 8 {
		return uuid[:8]
	}
	return uuid
}

// formatTimeWithOffset 根据时区偏移格式化时间
func formatTimeWithOffset(t time.Time, tzOffset *int) string {
	var loc *time.Location
	var tzName string

	if tzOffset != nil {
		offset := *tzOffset
		loc = time.FixedZone(fmt.Sprintf("UTC%+d", offset), offset*3600)
		if offset >= 0 {
			tzName = fmt.Sprintf("GMT+%d", offset)
		} else {
			tzName = fmt.Sprintf("GMT%d", offset)
		}
	} else {
		loc = t.Location()
		tzName = t.Format("MST")
	}

	return t.In(loc).Format("2006-01-02 15:04:05") + " " + tzName
}

func getRegionShort(region string) string {
	// 提取国旗 emoji 后的地区代码
	if len(region) == 0 {
		return "-"
	}

	// 常见国旗映射
	regionMap := map[string]string{
		"🇭🇰": "HK",
		"🇨🇳": "CN",
		"🇺🇸": "US",
		"🇯🇵": "JP",
		"🇸🇬": "SG",
		"🇰🇷": "KR",
		"🇬🇧": "UK",
		"🇩🇪": "DE",
		"🇫🇷": "FR",
		"🇳🇱": "NL",
		"🇦🇺": "AU",
		"🇨🇦": "CA",
		"🇷🇺": "RU",
		"🇮🇳": "IN",
		"🇹🇼": "TW",
	}

	for flag, code := range regionMap {
		if strings.Contains(region, flag) {
			return code
		}
	}

	// 如果是短字符串，直接返回
	if len(region) <= 4 {
		return region
	}

	// 截取前4个字符
	runes := []rune(region)
	if len(runes) > 4 {
		return string(runes[:4])
	}
	return region
}

func truncateString(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-1]) + "…"
}
