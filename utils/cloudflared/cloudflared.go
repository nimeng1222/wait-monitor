package cloudflared

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wait/wait/utils/httpguard"
)

const (
	// review-2026-11-30 P1-3: bound cloudflared binary downloads and timeouts.
	cloudflaredDownloadTimeout = 5 * time.Minute
	maxCloudflaredDownloadSize = 300 << 20 // 300 MiB
)

var (
	httpGet = func(downloadURL string) (*http.Response, error) {
		return httpguard.NewSafeClient(cloudflaredDownloadTimeout).Get(downloadURL)
	}
	cloudflaredMaxDownloadBytes int64 = maxCloudflaredDownloadSize
	execCommand                       = exec.Command
	cloudflaredStartupDelay           = 5 * time.Second
)

func downloadCloudflared(downloadURL, filePath string) error {
	log.Println("downloading cloudflared...")
	resp, err := httpGet(downloadURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("failed to download cloudflared: unexpected status %s", resp.Status)
	}
	limit := cloudflaredMaxDownloadBytes
	if limit <= 0 {
		limit = maxCloudflaredDownloadSize
	}
	if resp.ContentLength > limit {
		return fmt.Errorf("cloudflared download exceeds size limit (%d bytes)", limit)
	}
	out, err := os.Create(filePath)
	if err != nil {
		return err
	}
	shouldCleanup := true
	defer func() {
		if shouldCleanup {
			if removeErr := os.Remove(filePath); removeErr != nil && !os.IsNotExist(removeErr) {
				log.Printf("failed to remove partial cloudflared download %s: %v", filePath, removeErr)
			}
		}
	}()

	written, err := io.Copy(out, io.LimitReader(resp.Body, limit+1))
	closeErr := out.Close() // 先关闭文件
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if written > limit {
		return fmt.Errorf("cloudflared download exceeds size limit (%d bytes)", limit)
	}
	if runtime.GOOS != "windows" {
		err = os.Chmod(filePath, 0755)
		if err != nil {
			return err
		}
	}
	shouldCleanup = false
	return nil
}

// cloudflaredCmd 受 cloudflaredMu 保护（review-P2 #37）。
// 原本是裸全局变量：RunCloudflared 写入与 Kill（OnShutdown 触发）读写无锁，
// 存在数据竞争。Kill 通常在优雅关闭时被调用，Run 在启动阶段，并发窗口小但
// 必须保证 happens-before。
var (
	cloudflaredCmd *exec.Cmd
	cloudflaredMu  sync.Mutex
)

func isGzipArchive(filePath string) bool {
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer file.Close()

	header := make([]byte, 2)
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}

	return header[0] == 0x1f && header[1] == 0x8b
}

func extractTarGzBinary(archivePath, filePath string) error {
	archive, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()

	gzr, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("no executable found in archive %s", archivePath)
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}

		out, err := os.Create(filePath)
		if err != nil {
			return err
		}
		// 限制解压体积，防止畸形归档的解压炸弹（review-fix S-L4）。cloudflared 二进制约 50–120MB。
		const maxCloudflaredSize = 300 << 20 // 300MB
		written, err := io.Copy(out, io.LimitReader(tr, maxCloudflaredSize+1))
		if err != nil {
			out.Close()
			return err
		}
		if written > maxCloudflaredSize {
			out.Close()
			os.Remove(filePath)
			return fmt.Errorf("cloudflared archive entry exceeds size limit")
		}
		if err := out.Close(); err != nil {
			return err
		}
		return os.Chmod(filePath, 0755)
	}
}

func ensureDarwinExecutable(filePath, archivePath string) (string, error) {
	if _, err := os.Stat(filePath); err == nil && !isGzipArchive(filePath) {
		return filePath, nil
	}

	legacyArchivePath := filePath
	legacyExecPath := filePath + ".bin"
	if _, err := os.Stat(archivePath); err == nil {
		return filePath, extractTarGzBinary(archivePath, filePath)
	}
	if _, err := os.Stat(legacyExecPath); err == nil && !isGzipArchive(legacyExecPath) {
		return legacyExecPath, nil
	}
	if _, err := os.Stat(legacyArchivePath); err == nil && isGzipArchive(legacyArchivePath) {
		return legacyExecPath, extractTarGzBinary(legacyArchivePath, legacyExecPath)
	}

	return "", fmt.Errorf("cloudflared archive not found")
}

func isCloudflaredReadyLog(line string) bool {
	line = strings.ToLower(line)
	return strings.Contains(line, "registered tunnel connection") ||
		strings.Contains(line, "connection registered")
}

func streamCloudflaredLogs(reader io.Reader, ready chan<- struct{}) {
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := scanner.Text()
		log.Printf("[cloudflared] %s", line)
		if isCloudflaredReadyLog(line) {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}
}

func RunCloudflared() error {
	var (
		downloadURL string
		fileName    = "cloudflared"
	)
	token := strings.TrimSpace(os.Getenv("WAIT_CLOUDFLARED_TOKEN"))
	if token == "" {
		return fmt.Errorf("WAIT_CLOUDFLARED_TOKEN is required")
	}
	if _, err := os.Stat("data"); os.IsNotExist(err) {
		os.Mkdir("data", 0755)
	}

	switch runtime.GOOS {
	case "windows":
		fileName = "cloudflared.exe"
		switch runtime.GOARCH {
		case "amd64":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-windows-amd64.exe"
		case "386":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-windows-386.exe"
		default:
			return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
		}
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64"
		case "386":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-386"
		case "arm":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-arm"
		case "arm64":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-arm64"
		default:
			return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
		}
	case "darwin":
		switch runtime.GOARCH {
		case "amd64":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-amd64.tgz"
		case "arm64":
			downloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-arm64.tgz"
		default:
			return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
		}
	default:
		return fmt.Errorf("unsupported os: %s", runtime.GOOS)
	}

	filePath := "data/" + fileName
	downloadPath := filePath
	if runtime.GOOS == "darwin" {
		downloadPath = filePath + ".tgz"
	}
	needDownload := false
	if _, err := os.Stat(downloadPath); os.IsNotExist(err) {
		needDownload = true
		if runtime.GOOS == "darwin" {
			if _, legacyErr := os.Stat(filePath); legacyErr == nil {
				needDownload = false
			}
		}
	}
	if needDownload {
		err := downloadCloudflared(downloadURL, downloadPath)
		if err != nil {
			return err
		}
	}
	if runtime.GOOS == "darwin" {
		var err error
		filePath, err = ensureDarwinExecutable(filePath, downloadPath)
		if err != nil {
			return err
		}
	}

	// review-2026-11-30 P1-3: pass the tunnel token via TUNNEL_TOKEN env var instead
	// of command-line argv so the secret does not appear in process listings (ps / /proc).
	args := []string{"tunnel", "--no-autoupdate", "run"}

	cmd := execCommand(filePath, args...)
	baseEnv := cmd.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	filteredEnv := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		if strings.HasPrefix(kv, "TUNNEL_TOKEN=") {
			continue
		}
		filteredEnv = append(filteredEnv, kv)
	}
	cmd.Env = append(filteredEnv, "TUNNEL_TOKEN="+token)
	cloudflaredMu.Lock()
	cloudflaredCmd = cmd
	cloudflaredMu.Unlock()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ready := make(chan struct{}, 1)
	waitErr := make(chan error, 1)
	var startupComplete atomic.Bool

	go streamCloudflaredLogs(stdout, ready)
	go streamCloudflaredLogs(stderr, ready)
	go func() {
		err := cmd.Wait()
		if !startupComplete.Load() {
			waitErr <- err
			return
		}
		if err != nil {
			log.Printf("cloudflared exited with error: %v", err)
		} else {
			log.Println("cloudflared exited successfully")
		}
	}()

	timer := time.NewTimer(cloudflaredStartupDelay)
	defer timer.Stop()
	select {
	case <-ready:
		startupComplete.Store(true)
	case err := <-waitErr:
		startupComplete.Store(true)
		cloudflaredMu.Lock()
		cloudflaredCmd = nil
		cloudflaredMu.Unlock()
		if err != nil {
			return fmt.Errorf("cloudflared exited during startup: %w", err)
		}
		return fmt.Errorf("cloudflared exited during startup")
	case <-timer.C:
		startupComplete.Store(true)
		Kill()
		return fmt.Errorf("timed out waiting for cloudflared tunnel readiness")
	}
	log.Println("cloudflared started")
	return nil
}

func Kill() {
	cloudflaredMu.Lock()
	defer cloudflaredMu.Unlock()
	if cloudflaredCmd != nil && cloudflaredCmd.Process != nil {
		err := cloudflaredCmd.Process.Kill()
		if err != nil {
			log.Printf("failed to kill cloudflared: %v", err)
		} else {
			log.Println("cloudflared killed")
		}
		cloudflaredCmd = nil
	}
}
