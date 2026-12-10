package cloudflared

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wait/wait/utils/httpguard"
)

const (
	// review-2026-11-30 P1-3 / review-2026-12-10 M-M2: bound cloudflared binary
	// downloads, pin an audited upstream release tag, and enforce SHA-256 verification.
	cloudflaredDownloadTimeout = 5 * time.Minute
	maxCloudflaredDownloadSize = 300 << 20 // 300 MiB
	cloudflaredPinnedVersion   = "2026.12.0"
	cloudflaredReleaseBaseURL  = "https://github.com/cloudflare/cloudflared/releases/download/" + cloudflaredPinnedVersion + "/"
)

// Official SHA-256 checksums for cloudflare/cloudflared release 2026.12.0.
// Operators can override via WAIT_CLOUDFLARED_SHA256 or supply a preinstalled
// binary via WAIT_CLOUDFLARED_BINARY. review-2026-12-10 M-M2
var cloudflaredAssetSHA256 = map[string]string{
	"cloudflared-windows-amd64.exe": "d0e5ea55d46d0d28e5b55029f5a960b08751594634eb75e43652aeeb0082bcba",
	"cloudflared-windows-386.exe":   "77b5d4ca359c6672b8a4904777cdb073f868cad23c52d5bedf7d245ed545e7c4",
	"cloudflared-linux-amd64":       "55a73f40dfac9bee4a3bde83d8e8ff9364ba35816c4921adca949dc4fb9ba3ef",
	"cloudflared-linux-386":         "91f85383f7e22e59c0dd0ff6cbb5063bb4784c34cb9905c4aa5b76cd82205a7c",
	"cloudflared-linux-arm":         "df03c66aee487f6b4e51329ae170eb1179ccfd967bf0bca9e992966bc36a04a0",
	"cloudflared-linux-arm64":       "113022beb797eb4bb1fa4a32f451aac7ea013dbfad1a55ee22b59c424bf2d373",
	"cloudflared-darwin-amd64.tgz":  "0a36e20797f48bf8db09baa95a99a5f1293ebdc027b46ad9bc82b3166e0d791b",
	"cloudflared-darwin-arm64.tgz":  "95b34a85e06aa1d11e3b62fc305fa41078f33db0774f9c6ef5a298f52b1ba9dc",
}

var (
	httpGet = func(downloadURL string) (*http.Response, error) {
		return httpguard.NewSafeClient(cloudflaredDownloadTimeout).Get(downloadURL)
	}
	verifyCloudflaredSHA256           = defaultVerifyCloudflaredSHA256
	cloudflaredMaxDownloadBytes int64 = maxCloudflaredDownloadSize
	execCommand                       = exec.Command
	cloudflaredStartupDelay           = 5 * time.Second
)

func defaultVerifyCloudflaredSHA256(downloadURL, actualHex string) error {
	expected := strings.ToLower(strings.TrimSpace(os.Getenv("WAIT_CLOUDFLARED_SHA256")))
	if expected == "" {
		asset := path.Base(downloadURL)
		expected = cloudflaredAssetSHA256[asset]
	}
	if expected == "" {
		return fmt.Errorf("missing pinned SHA-256 checksum for cloudflared asset %q; set WAIT_CLOUDFLARED_SHA256 or WAIT_CLOUDFLARED_BINARY", path.Base(downloadURL))
	}
	actual := strings.ToLower(strings.TrimSpace(actualHex))
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return fmt.Errorf("cloudflared SHA-256 mismatch: got %s, expected %s", actual, expected)
	}
	return nil
}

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

	// review-2026-12-10 M-M2: write to 0o600 temp file -> verify SHA-256 -> chmod 0o755 -> atomic rename.
	dir := filepath.Dir(filePath)
	out, err := os.CreateTemp(dir, ".cloudflared-dl-*")
	if err != nil {
		return err
	}
	tmpPath := out.Name()
	shouldCleanup := true
	defer func() {
		if shouldCleanup {
			if removeErr := os.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
				log.Printf("failed to remove partial cloudflared download %s: %v", tmpPath, removeErr)
			}
		}
	}()
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return err
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, limit+1))
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if written > limit {
		return fmt.Errorf("cloudflared download exceeds size limit (%d bytes)", limit)
	}
	if err := verifyCloudflaredSHA256(downloadURL, hex.EncodeToString(hasher.Sum(nil))); err != nil {
		return err
	}
	if runtime.GOOS != "windows" && !strings.HasSuffix(filePath, ".tgz") {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		return err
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
		// review-2026-12-10 M-M2: only extract the regular file matching basename "cloudflared".
		cleanEntry := path.Clean(strings.ReplaceAll(header.Name, "\\", "/"))
		if path.Base(cleanEntry) != "cloudflared" {
			continue
		}

		out, err := os.CreateTemp(filepath.Dir(filePath), ".cloudflared-bin-*")
		if err != nil {
			return err
		}
		tmpPath := out.Name()
		if err := out.Chmod(0o600); err != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		// 限制解压体积，防止畸形归档的解压炸弹（review-fix S-L4）。cloudflared 二进制约 50–120MB。
		const maxCloudflaredSize = 300 << 20 // 300MB
		written, err := io.Copy(out, io.LimitReader(tr, maxCloudflaredSize+1))
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if written > maxCloudflaredSize {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("cloudflared archive entry exceeds size limit")
		}
		if err := out.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Rename(tmpPath, filePath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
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

// filterCloudflaredEnv strips sensitive Wait/Admin secrets from the child
// process environment while preserving non-sensitive system and test helper vars.
// review-2026-12-10 M-M2
func filterCloudflaredEnv(baseEnv []string, token string) []string {
	filtered := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if upper == "TUNNEL_TOKEN" ||
			strings.HasPrefix(upper, "WAIT_") ||
			strings.HasPrefix(upper, "ADMIN_") {
			continue
		}
		filtered = append(filtered, kv)
	}
	return append(filtered, "TUNNEL_TOKEN="+token)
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

	var filePath string
	// review-2026-12-10 M-M2: allow operators to use a system-installed binary via WAIT_CLOUDFLARED_BINARY.
	if configuredBin := strings.TrimSpace(os.Getenv("WAIT_CLOUDFLARED_BINARY")); configuredBin != "" {
		info, err := os.Stat(configuredBin)
		if err != nil {
			return fmt.Errorf("WAIT_CLOUDFLARED_BINARY is not accessible: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("WAIT_CLOUDFLARED_BINARY must point to a regular executable file")
		}
		filePath = configuredBin
	} else {
		if err := os.MkdirAll("data", 0o700); err != nil {
			return fmt.Errorf("failed to create data directory: %w", err)
		}

		switch runtime.GOOS {
		case "windows":
			fileName = "cloudflared.exe"
			switch runtime.GOARCH {
			case "amd64":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-windows-amd64.exe"
			case "386":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-windows-386.exe"
			default:
				return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
			}
		case "linux":
			switch runtime.GOARCH {
			case "amd64":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-linux-amd64"
			case "386":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-linux-386"
			case "arm":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-linux-arm"
			case "arm64":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-linux-arm64"
			default:
				return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
			}
		case "darwin":
			switch runtime.GOARCH {
			case "amd64":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-darwin-amd64.tgz"
			case "arm64":
				downloadURL = cloudflaredReleaseBaseURL + "cloudflared-darwin-arm64.tgz"
			default:
				return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
			}
		default:
			return fmt.Errorf("unsupported os: %s", runtime.GOOS)
		}

		filePath = "data/" + fileName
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
	}

	// review-2026-11-30 P1-3 / review-2026-12-10 M-M2: pass the tunnel token via
	// TUNNEL_TOKEN env var and strip sensitive parent WAIT_*/ADMIN_* variables.
	args := []string{"tunnel", "--no-autoupdate", "run"}

	cmd := execCommand(filePath, args...)
	baseEnv := cmd.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cmd.Env = filterCloudflaredEnv(baseEnv, token)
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
