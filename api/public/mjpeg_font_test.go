package public

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/image/font/gofont/goregular"
)

// review-2026-07-27：initFont 在 ./data/font.ttf 缺失时会去 fontURL 真实下载 MiSans，
// 导致本包的测试（public_test.go、mjpeg_render_lock_test.go 都调 initFont）在无网络
// 环境（CI）里依赖外部下载。这里在跑任何测试之前，把 goregular 的 TTF 写进临时目录
// 并让 fontPath 指过去 —— 字体走"从文件加载"分支，全程离线。
//
// 用 TestMain 而不是逐测试替换：initFont 内部是 sync.Once，进程里谁先触发谁生效，
// 只有"所有测试开始之前"设置 fontPath 才能保证下载分支不会被任何测试触发。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "wait-mjpeg-test-font")
	if err != nil {
		panic(err)
	}
	fontPath = filepath.Join(dir, "font.ttf")
	if err := os.WriteFile(fontPath, goregular.TTF, 0600); err != nil {
		panic(err)
	}

	code := m.Run()

	_ = os.RemoveAll(dir)
	os.Exit(code)
}
