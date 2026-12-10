package cloudflared

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDownloadCloudflaredRejectsNon2xxAndCleansPartial(t *testing.T) {
	prevHTTPGet := httpGet
	httpGet = func(url string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Status:     "404 Not Found",
			Body:       io.NopCloser(strings.NewReader("nope")),
		}, nil
	}
	t.Cleanup(func() {
		httpGet = prevHTTPGet
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "cloudflared")

	err := downloadCloudflared("https://example.invalid/cloudflared", target)
	if err == nil || !strings.Contains(err.Error(), "unexpected status") {
		t.Fatalf("expected non-2xx download to fail, got %v", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed download to leave no file, stat err=%v", statErr)
	}
}

func TestDownloadCloudflaredRejectsOversizedBodyAndCleansPartial(t *testing.T) {
	prevHTTPGet := httpGet
	prevMax := cloudflaredMaxDownloadBytes
	cloudflaredMaxDownloadBytes = 16
	httpGet = func(url string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 32))),
		}, nil
	}
	t.Cleanup(func() {
		httpGet = prevHTTPGet
		cloudflaredMaxDownloadBytes = prevMax
	})

	target := filepath.Join(t.TempDir(), "cloudflared")
	err := downloadCloudflared("https://example.invalid/cloudflared", target)
	if err == nil || !strings.Contains(err.Error(), "exceeds size limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("expected oversized partial file to be removed, stat err=%v", statErr)
	}
}

func TestRunCloudflaredPassesTokenViaEnvNotArgs(t *testing.T) {
	prepareCloudflaredTestEnvironment(t)
	prevExec := execCommand
	prevDelay := cloudflaredStartupDelay
	var capturedArgs []string
	var capturedCmd *exec.Cmd
	execCommand = func(command string, args ...string) *exec.Cmd {
		capturedArgs = append([]string(nil), args...)
		cmdArgs := []string{"-test.run=TestCloudflaredHelperProcess", "--", command}
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(),
			"GO_WANT_CLOUDFLARED_HELPER=1",
			"CLOUDFLARED_HELPER_MODE=ready",
		)
		capturedCmd = cmd
		return cmd
	}
	cloudflaredStartupDelay = 500 * time.Millisecond
	t.Cleanup(func() {
		execCommand = prevExec
		cloudflaredStartupDelay = prevDelay
		Kill()
	})

	if err := RunCloudflared(); err != nil {
		t.Fatalf("RunCloudflared failed: %v", err)
	}
	for _, arg := range capturedArgs {
		if arg == "--token" || strings.Contains(arg, "test-token") {
			t.Fatalf("cloudflared token leaked into argv: %v", capturedArgs)
		}
	}
	foundEnv := false
	for _, kv := range capturedCmd.Env {
		if kv == "TUNNEL_TOKEN=test-token" {
			foundEnv = true
			break
		}
	}
	if !foundEnv {
		t.Fatalf("expected TUNNEL_TOKEN=test-token in child env")
	}
}

func TestRunCloudflaredRequiresToken(t *testing.T) {
	prev := os.Getenv("WAIT_CLOUDFLARED_TOKEN")
	t.Cleanup(func() {
		os.Setenv("WAIT_CLOUDFLARED_TOKEN", prev)
	})
	os.Unsetenv("WAIT_CLOUDFLARED_TOKEN")

	if err := RunCloudflared(); err == nil || !strings.Contains(err.Error(), "WAIT_CLOUDFLARED_TOKEN") {
		t.Fatalf("expected missing token to fail, got %v", err)
	}
}

func TestRunCloudflaredFailsWhenProcessExitsDuringStartup(t *testing.T) {
	prepareCloudflaredTestEnvironment(t)
	withCloudflaredExecStub(t, "exit")

	err := RunCloudflared()
	if err == nil || !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("expected fast startup exit to fail, got %v", err)
	}
}

func TestRunCloudflaredReturnsAfterReadyLog(t *testing.T) {
	prepareCloudflaredTestEnvironment(t)
	withCloudflaredExecStub(t, "ready")
	defer Kill()

	err := RunCloudflared()
	if err != nil {
		t.Fatalf("RunCloudflared failed: %v", err)
	}
}

func TestCloudflaredHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CLOUDFLARED_HELPER") != "1" {
		return
	}

	mode := os.Getenv("CLOUDFLARED_HELPER_MODE")
	switch mode {
	case "exit":
		fmt.Fprintln(os.Stderr, "startup failure")
		os.Exit(1)
	case "ready":
		fmt.Fprintln(os.Stderr, "INF Registered tunnel connection connIndex=0 connection=1")
		select {}
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q", mode)
		os.Exit(2)
	}
}

func withCloudflaredExecStub(t *testing.T, mode string) {
	t.Helper()

	prevExec := execCommand
	prevDelay := cloudflaredStartupDelay
	execCommand = func(command string, args ...string) *exec.Cmd {
		cmdArgs := []string{"-test.run=TestCloudflaredHelperProcess", "--", command}
		cmdArgs = append(cmdArgs, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(),
			"GO_WANT_CLOUDFLARED_HELPER=1",
			"CLOUDFLARED_HELPER_MODE="+mode,
		)
		return cmd
	}
	cloudflaredStartupDelay = 500 * time.Millisecond

	t.Cleanup(func() {
		execCommand = prevExec
		cloudflaredStartupDelay = prevDelay
		Kill()
	})
}

func prepareCloudflaredTestEnvironment(t *testing.T) {
	t.Helper()

	prevToken := os.Getenv("WAIT_CLOUDFLARED_TOKEN")
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd failed: %v", err)
	}

	t.Cleanup(func() {
		os.Setenv("WAIT_CLOUDFLARED_TOKEN", prevToken)
		if chdirErr := os.Chdir(prevDir); chdirErr != nil {
			t.Fatalf("restore cwd failed: %v", chdirErr)
		}
	})

	os.Setenv("WAIT_CLOUDFLARED_TOKEN", "test-token")

	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir failed: %v", err)
	}
	if err := os.MkdirAll("data", 0755); err != nil {
		t.Fatalf("mkdir data failed: %v", err)
	}

	fileName := "cloudflared"
	if runtime.GOOS == "windows" {
		fileName = "cloudflared.exe"
	}

	filePath := filepath.Join("data", fileName)
	if runtime.GOOS == "darwin" {
		if err := writeTarGzBinary(filePath + ".tgz"); err != nil {
			t.Fatalf("write darwin archive failed: %v", err)
		}
		return
	}

	if err := os.WriteFile(filePath, []byte("stub"), 0755); err != nil {
		t.Fatalf("write stub binary failed: %v", err)
	}
}

func writeTarGzBinary(path string) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	gzw := gzip.NewWriter(file)
	defer gzw.Close()

	tw := tar.NewWriter(gzw)
	defer tw.Close()

	content := []byte("stub")
	header := &tar.Header{
		Name: "cloudflared",
		Mode: 0755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	if _, err := tw.Write(content); err != nil {
		return err
	}
	return nil
}

// review-2026-12-10 M-M2: verify SHA-256 verification (rejection + override),
// WAIT_CLOUDFLARED_BINARY resolution, tar extraction allowlisting, and env scrubbing.
func TestDownloadCloudflaredVerifiesSHA256AndAtomicInstall(t *testing.T) {
	payload := []byte("fake-cloudflared-binary-payload")
	sum := sha256.Sum256(payload)
	validHex := hex.EncodeToString(sum[:])

	prevHTTPGet := httpGet
	httpGet = func(url string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(string(payload))),
		}, nil
	}
	t.Cleanup(func() { httpGet = prevHTTPGet })

	// Mismatching SHA-256 must reject and leave no target file behind.
	t.Setenv("WAIT_CLOUDFLARED_SHA256", strings.Repeat("0", 64))
	badTarget := filepath.Join(t.TempDir(), "cloudflared")
	if err := downloadCloudflared("https://example.invalid/cloudflared-linux-amd64", badTarget); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
	if _, err := os.Stat(badTarget); !os.IsNotExist(err) {
		t.Fatalf("expected mismatched download not to be installed, stat err=%v", err)
	}

	// Matching SHA-256 installs atomically.
	t.Setenv("WAIT_CLOUDFLARED_SHA256", validHex)
	okTarget := filepath.Join(t.TempDir(), "cloudflared")
	if err := downloadCloudflared("https://example.invalid/cloudflared-linux-amd64", okTarget); err != nil {
		t.Fatalf("expected matching SHA-256 download to succeed, got %v", err)
	}
	got, err := os.ReadFile(okTarget)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("installed payload=%q err=%v", string(got), err)
	}
}

func TestExtractTarGzBinaryOnlyExtractsCloudflaredRegularFile(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "bundle.tgz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	// First entry: decoy file with different basename.
	decoy := []byte("decoy-not-cloudflared")
	_ = tw.WriteHeader(&tar.Header{Name: "README.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(decoy))})
	_, _ = tw.Write(decoy)
	// Second entry: symlink named cloudflared (must be ignored!).
	_ = tw.WriteHeader(&tar.Header{Name: "cloudflared", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	// Third entry: actual regular binary in subdir.
	bin := []byte("real-cloudflared")
	_ = tw.WriteHeader(&tar.Header{Name: "bin/cloudflared", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(bin))})
	_, _ = tw.Write(bin)
	_ = tw.Close()
	_ = gzw.Close()
	_ = f.Close()

	out := filepath.Join(dir, "cloudflared")
	if err := extractTarGzBinary(archivePath, out); err != nil {
		t.Fatalf("extractTarGzBinary failed: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "real-cloudflared" {
		t.Fatalf("extracted binary=%q err=%v", string(got), err)
	}
}

func TestFilterCloudflaredEnvStripsSecretsAndKeepsToken(t *testing.T) {
	env := filterCloudflaredEnv([]string{
		"PATH=/usr/bin",
		"WAIT_API_KEY=secret-api",
		"WAIT_CLOUDFLARED_TOKEN=dup-token",
		"ADMIN_PASSWORD=hunter2",
		"TUNNEL_TOKEN=stale-token",
		"GO_WANT_CLOUDFLARED_HELPER=1",
		"CLOUDFLARED_HELPER_MODE=ready",
	}, "fresh-token")

	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"WAIT_API_KEY", "WAIT_CLOUDFLARED_TOKEN", "ADMIN_PASSWORD", "stale-token"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("sensitive env %q leaked into child env: %v", forbidden, env)
		}
	}
	for _, required := range []string{"PATH=/usr/bin", "TUNNEL_TOKEN=fresh-token", "GO_WANT_CLOUDFLARED_HELPER=1", "CLOUDFLARED_HELPER_MODE=ready"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("required env %q missing from child env: %v", required, env)
		}
	}
}

func TestRunCloudflaredUsesBinaryEnvOverride(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sys-cloudflared")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAIT_CLOUDFLARED_TOKEN", "override-token")
	t.Setenv("WAIT_CLOUDFLARED_BINARY", bin)

	var capturedBin string
	prevExec := execCommand
	prevDelay := cloudflaredStartupDelay
	execCommand = func(command string, args ...string) *exec.Cmd {
		capturedBin = command
		cmdArgs := []string{"-test.run=TestCloudflaredHelperProcess", "--", command}
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(),
			"GO_WANT_CLOUDFLARED_HELPER=1",
			"CLOUDFLARED_HELPER_MODE=ready",
		)
		return cmd
	}
	cloudflaredStartupDelay = 500 * time.Millisecond
	t.Cleanup(func() {
		execCommand = prevExec
		cloudflaredStartupDelay = prevDelay
		Kill()
	})

	if err := RunCloudflared(); err != nil {
		t.Fatalf("RunCloudflared with WAIT_CLOUDFLARED_BINARY failed: %v", err)
	}
	if capturedBin != bin {
		t.Fatalf("exec command=%q, want %q", capturedBin, bin)
	}
}
