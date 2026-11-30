package public

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/database/dbcore"
)

// 字体加载与回退行为测试（review-2026-10-05）。
//
// 旧版需要 TestMain 预先把 goregular 写进临时目录并让 fontPath 指过去，否则 initFont
// 会在测试进程里真实访问外部域名下载 MiSans。字体改为 go:embed 内嵌后，
// initFont 全程离线、不触碰文件系统，TestMain 接缝随之删除。

// TestEmbeddedFontInitializes 内嵌字体必须能解析成功：这是构建期产物自检——
// 字体损坏的二进制在这里被 CI 拦下，而不是让所有 mjpeg 流静默回退到 ASCII 字体。
func TestEmbeddedFontInitializes(t *testing.T) {
	initFont()

	fontMutex.RLock()
	ready, ferr, loadedFont := fontReady, fontError, parsedFont
	fontMutex.RUnlock()

	if ferr != nil {
		t.Fatalf("embedded font failed to parse: %v", ferr)
	}
	if !ready {
		t.Fatal("fontReady should be true after initFont")
	}
	if loadedFont == nil {
		t.Fatal("parsedFont should be non-nil after initFont")
	}
	normal, bold, cleanup, err := newRenderFontFaces(loadedFont)
	if err != nil {
		t.Fatalf("newRenderFontFaces failed: %v", err)
	}
	defer cleanup()
	if normal == nil || bold == nil {
		t.Fatal("render font faces should be non-nil")
	}
}

// TestLoadFontFromBytesRejectsCorruptData 畸形字节必须返回错误且不 panic
// （x/image/sfnt 对畸形输入存在 panic 路径，loadFontFromBytes 内有 recover），
// 同时不能污染全局字体状态——回退路径的前提是"fontReady=false + fontError 有值"，
// 而不是半初始化的 face。
func TestLoadFontFromBytesRejectsCorruptData(t *testing.T) {
	fontMutex.RLock()
	fontBefore := parsedFont
	fontMutex.RUnlock()

	if err := loadFontFromBytes([]byte("this is not a font")); err == nil {
		t.Fatal("expected an error for corrupt font bytes")
	}
	// nil / 空输入同样必须安全：recover 防护的目的是任何畸形输入都不能打崩进程
	if err := loadFontFromBytes(nil); err == nil {
		t.Fatal("expected an error for nil font bytes")
	}

	fontMutex.RLock()
	fontAfter := parsedFont
	fontMutex.RUnlock()
	if fontBefore != fontAfter {
		t.Error("global parsedFont must not change when parsing fails")
	}
}

// TestRenderFrameFallsBackToBasicFontWhenFontUnavailable 模拟内嵌字体解析失败后的
// 全局状态，验证回退行为：renderFrame 仍产出完整状态图（basicfont 渲染），不 panic、
// 不返回 nil，端点保持可用。不返回 503 的理由见 mjpeg.go embeddedFont 处的方案说明：
// 字体构建损坏属于构建期缺陷，由 TestEmbeddedFontInitializes 在 CI 拦截。
func TestRenderFrameFallsBackToBasicFontWhenFontUnavailable(t *testing.T) {
	_ = dbcore.GetDBInstance()

	fontMutex.Lock()
	prevReady, prevErr, prevFont := fontReady, fontError, parsedFont
	fontReady, fontError = false, errors.New("font parse failed")
	parsedFont = nil
	fontMutex.Unlock()
	t.Cleanup(func() {
		fontMutex.Lock()
		fontReady, fontError, parsedFont = prevReady, prevErr, prevFont
		fontMutex.Unlock()
	})

	img := renderFrame(context.Background(), "zh", nil)
	if img == nil {
		t.Fatal("fallback render must still produce a frame")
	}
	if img.Bounds().Empty() {
		t.Fatal("fallback frame must not be empty")
	}
}

// TestRenderFrameBytesConcurrentDistinctKeysIsRaceFree 验证 review-2026-11-30 P1-1：
// 多个不同 lang / tz_offset 键并发渲染并触发缓存写入与清理时，不得触发
// frameCache 并发读写或 opentype.Face 内部缓冲的数据竞争。
func TestRenderFrameBytesConcurrentDistinctKeysIsRaceFree(t *testing.T) {
	_ = dbcore.GetDBInstance()
	initFont()

	prevTTL := frameCacheTTLDuration
	frameCacheTTLDuration = time.Nanosecond
	t.Cleanup(func() {
		frameCacheTTLDuration = prevTTL
		frameCacheMu.Lock()
		clearFrameCacheLocked()
		frameCacheMu.Unlock()
	})

	frameCacheMu.Lock()
	clearFrameCacheLocked()
	frameCacheMu.Unlock()

	langs := []string{"en", "zh"}
	offsets := []int{-8, 0, 8, 12}

	var wg sync.WaitGroup
	for _, lang := range langs {
		for _, off := range offsets {
			lang := lang
			offset := off
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 3; i++ {
					data, ok := renderFrameBytes(context.Background(), lang, &offset)
					if !ok || len(data) == 0 {
						t.Errorf("renderFrameBytes(%s, %d) failed", lang, offset)
						return
					}
				}
			}()
		}
	}
	wg.Wait()
}
