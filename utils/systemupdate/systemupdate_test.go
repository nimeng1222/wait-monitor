package systemupdate

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testReleaseFixture struct {
	key          *ecdsa.PrivateKey
	assetName    string
	binary       []byte
	binarySig    []byte
	checksums    []byte
	checksumsSig []byte
}

func newTestSigningKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

func signTestBytes(t *testing.T, key *ecdsa.PrivateKey, data []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(data)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return sig
}

func useTestSigningKey(t *testing.T, key *ecdsa.PrivateKey) {
	t.Helper()
	old := releaseSignaturePublicKey
	releaseSignaturePublicKey = &key.PublicKey
	t.Cleanup(func() { releaseSignaturePublicKey = old })
}

func buildFixture(t *testing.T, key *ecdsa.PrivateKey, assetName string, binary []byte) *testReleaseFixture {
	t.Helper()
	digest := sha256.Sum256(binary)
	checksums := []byte(fmt.Sprintf("%s  wait-main/%s\n", hex.EncodeToString(digest[:]), assetName))
	return &testReleaseFixture{
		key:          key,
		assetName:    assetName,
		binary:       binary,
		binarySig:    signTestBytes(t, key, binary),
		checksums:    checksums,
		checksumsSig: signTestBytes(t, key, checksums),
	}
}

func writeStagedFixture(t *testing.T, dir string, fixture *testReleaseFixture, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		fixture.assetName:                            fixture.binary,
		fixture.assetName + signatureAssetSuffix:     fixture.binarySig,
		releaseChecksumsAsset:                        fixture.checksums,
		releaseChecksumsAsset + signatureAssetSuffix: fixture.checksumsSig,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	digest := sha256.Sum256(fixture.binary)
	request := stagedRequest{
		Schema:       stagedRequestSchema,
		Version:      version,
		Asset:        fixture.assetName,
		BinarySHA256: hex.EncodeToString(digest[:]),
	}
	data, _ := json.Marshal(request)
	if err := os.WriteFile(filepath.Join(dir, stagedRequestFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

type releaseServerOptions struct {
	latestTag     string
	fixture       *testReleaseFixture
	rateLimited   bool
	blockBinary   chan struct{}
	binaryEntered chan struct{}
	tamperBinary  func([]byte) []byte
}

func startReleaseServer(t *testing.T, opts releaseServerOptions) *httptest.Server {
	t.Helper()
	var baseURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+releaseRepoSlug+"/releases", func(w http.ResponseWriter, r *http.Request) {
		if opts.rateLimited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1700000000")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		assets := []map[string]string{}
		if opts.fixture != nil {
			for _, name := range []string{
				opts.fixture.assetName,
				opts.fixture.assetName + signatureAssetSuffix,
				releaseChecksumsAsset,
				releaseChecksumsAsset + signatureAssetSuffix,
			} {
				assets = append(assets, map[string]string{
					"name":                 name,
					"browser_download_url": baseURL + "/assets/" + name,
				})
			}
		}
		releases := []map[string]any{
			{"tag_name": opts.latestTag, "draft": false, "prerelease": false, "assets": assets, "html_url": "https://example.test/release"},
			{"tag_name": "v9.9.9", "draft": true, "prerelease": false, "assets": []any{}},
			{"tag_name": "v9.9.8", "draft": false, "prerelease": true, "assets": []any{}},
			{"tag_name": "agent-v9.9.7", "draft": false, "prerelease": false, "assets": []any{}},
		}
		_ = json.NewEncoder(w).Encode(releases)
	})
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		if opts.fixture == nil {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/assets/")
		switch name {
		case opts.fixture.assetName:
			if opts.binaryEntered != nil {
				select {
				case opts.binaryEntered <- struct{}{}:
				default:
				}
			}
			if opts.blockBinary != nil {
				<-opts.blockBinary
			}
			data := opts.fixture.binary
			if opts.tamperBinary != nil {
				data = opts.tamperBinary(append([]byte(nil), data...))
			}
			_, _ = w.Write(data)
		case opts.fixture.assetName + signatureAssetSuffix:
			_, _ = w.Write(opts.fixture.binarySig)
		case releaseChecksumsAsset:
			_, _ = w.Write(opts.fixture.checksums)
		case releaseChecksumsAsset + signatureAssetSuffix:
			_, _ = w.Write(opts.fixture.checksumsSig)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewTLSServer(mux)
	baseURL = srv.URL
	oldAPI, oldDownload, oldTransport := githubAPIBase, githubDownloadBase, httpTransport
	githubAPIBase = srv.URL
	githubDownloadBase = srv.URL
	httpTransport = srv.Client().Transport
	t.Cleanup(func() {
		githubAPIBase, githubDownloadBase, httpTransport = oldAPI, oldDownload, oldTransport
		srv.Close()
	})
	return srv
}

func resetStateForTest(t *testing.T) {
	t.Helper()
	clearUpgradeState()
	t.Cleanup(clearUpgradeState)
}

func TestCompareVersionsAndReleaseSelection(t *testing.T) {
	if cmp, err := CompareVersions("0.1.85", "v0.1.86"); err != nil || cmp >= 0 {
		t.Fatalf("expected 0.1.85 < v0.1.86, got %d err=%v", cmp, err)
	}
	if cmp, err := CompareVersions("v0.1.86", "0.1.86"); err != nil || cmp != 0 {
		t.Fatalf("expected equal, got %d err=%v", cmp, err)
	}
	if cmp, err := CompareVersions("0.2.0", "0.1.99"); err != nil || cmp <= 0 {
		t.Fatalf("expected 0.2.0 > 0.1.99, got %d err=%v", cmp, err)
	}
	if _, err := CompareVersions("not-a-version", "0.1.0"); !errors.Is(err, ErrInvalidVersion) {
		t.Fatalf("expected ErrInvalidVersion, got %v", err)
	}

	releases := []Release{
		{TagName: "v0.1.86", Draft: false, Prerelease: false},
		{TagName: "v9.9.9", Draft: true},
		{TagName: "v9.9.8", Prerelease: true},
		{TagName: "agent-v9.9.7"},
		{TagName: "v0.1.87-rc1"},
		{TagName: "v0.1.87"},
		{TagName: "v0.1.88", Draft: false, Prerelease: false},
		{TagName: "v0.1.90", Prerelease: true},
	}
	latest, ok, err := selectLatestStableRelease(releases)
	if err != nil || !ok {
		t.Fatalf("selectLatestStableRelease failed: ok=%v err=%v", ok, err)
	}
	if latest.TagName != "v0.1.88" {
		t.Fatalf("expected v0.1.88, got %s", latest.TagName)
	}
	if _, ok, _ := selectLatestStableRelease([]Release{{TagName: "agent-v0.1.1"}, {TagName: "v0.1.1", Prerelease: true}}); ok {
		t.Fatal("expected no stable main release")
	}
}

func TestCheckForUpdateUsesSemverAndIgnoresNonMainReleases(t *testing.T) {
	fixture := buildFixture(t, newTestSigningKey(t), "wait-linux-amd64", []byte("new-binary"))
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", fixture: fixture})
	resetStateForTest(t)
	oldVersion := runningVersionFn
	runningVersionFn = func() string { return "0.1.85" }
	t.Cleanup(func() { runningVersionFn = oldVersion })

	result, err := CheckForUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if result.CurrentVersion != "0.1.85" || result.LatestVersion != "v0.1.86" || !result.HasUpdate {
		t.Fatalf("unexpected check result: %+v", result)
	}

	runningVersionFn = func() string { return "0.1.86" }
	result, err = CheckForUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdate equal: %v", err)
	}
	if result.HasUpdate {
		t.Fatalf("equal version must not report update: %+v", result)
	}
}

func TestCheckForUpdateMapsRateLimitToChineseMessage(t *testing.T) {
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", rateLimited: true})
	resetStateForTest(t)
	oldVersion := runningVersionFn
	runningVersionFn = func() string { return "0.1.85" }
	t.Cleanup(func() { runningVersionFn = oldVersion })

	_, err := CheckForUpdate(context.Background())
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if msg := UserMessage(err); !strings.Contains(msg, "限流") {
		t.Fatalf("expected Chinese rate limit hint, got %q", msg)
	}
}

func TestVerifyReleaseArtifactsRejectsSignatureAndHashFailures(t *testing.T) {
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture := buildFixture(t, key, "wait-linux-amd64", []byte("genuine-binary"))

	t.Run("valid", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		gotSHA, err := verifyReleaseArtifactsDir(dir, fixture.assetName)
		if err != nil {
			t.Fatalf("valid fixture rejected: %v", err)
		}
		if want := sha256.Sum256(fixture.binary); gotSHA != hex.EncodeToString(want[:]) {
			t.Fatalf("unexpected digest %s", gotSHA)
		}
	})

	t.Run("tampered binary fails checksum", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		_ = os.WriteFile(filepath.Join(dir, fixture.assetName), []byte("tampered-binary"), 0o600)
		if _, err := verifyReleaseArtifactsDir(dir, fixture.assetName); !errors.Is(err, ErrChecksum) {
			t.Fatalf("expected ErrChecksum, got %v", err)
		}
	})

	t.Run("tampered binary signature fails signature", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		badSig := append([]byte(nil), fixture.binarySig...)
		badSig[0] ^= 0xff
		_ = os.WriteFile(filepath.Join(dir, fixture.assetName+signatureAssetSuffix), badSig, 0o600)
		if _, err := verifyReleaseArtifactsDir(dir, fixture.assetName); !errors.Is(err, ErrSignature) {
			t.Fatalf("expected ErrSignature, got %v", err)
		}
	})

	t.Run("tampered checksums manifest fails signature", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		modified := bytes.ReplaceAll(fixture.checksums, []byte("wait-main/"), []byte("wait-other/"))
		_ = os.WriteFile(filepath.Join(dir, releaseChecksumsAsset), modified, 0o600)
		if _, err := verifyReleaseArtifactsDir(dir, fixture.assetName); !errors.Is(err, ErrSignature) {
			t.Fatalf("expected ErrSignature, got %v", err)
		}
	})

	t.Run("missing checksum entry rejected", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		sums := []byte("0000000000000000000000000000000000000000000000000000000000000000  wait-main/other\n")
		sig := signTestBytes(t, key, sums)
		_ = os.WriteFile(filepath.Join(dir, releaseChecksumsAsset), sums, 0o600)
		_ = os.WriteFile(filepath.Join(dir, releaseChecksumsAsset+signatureAssetSuffix), sig, 0o600)
		if _, err := verifyReleaseArtifactsDir(dir, fixture.assetName); !errors.Is(err, ErrChecksum) {
			t.Fatalf("expected ErrChecksum, got %v", err)
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		dir := t.TempDir()
		writeStagedFixture(t, dir, fixture, "v0.1.86")
		target := filepath.Join(dir, fixture.assetName)
		realCopy := filepath.Join(dir, "real-binary")
		if err := os.Rename(target, realCopy); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realCopy, target); err != nil {
			t.Fatal(err)
		}
		if _, err := verifyReleaseArtifactsDir(dir, fixture.assetName); err == nil {
			t.Fatal("expected symlink binary to be rejected")
		}
	})
}

func setupPrepareSeams(t *testing.T, exe string) (dataDir string) {
	t.Helper()
	root := t.TempDir()
	dataDir = filepath.Join(root, "data")
	oldPlatform := platformFn
	oldVersion := runningVersionFn
	oldHash := runningVersionHashFn
	oldSystemd := systemdManagedFn
	oldHook := selfUpgradeHookFn
	oldExe := executablePathFn
	oldDataDir := dataDirFn
	oldRestart := scheduleRestartFn
	platformFn = func() (string, string) { return "linux", "amd64" }
	runningVersionFn = func() string { return "0.1.85" }
	runningVersionHashFn = func() string { return "abc123" }
	systemdManagedFn = func() bool { return true }
	selfUpgradeHookFn = func() bool { return true }
	executablePathFn = func() (string, error) { return exe, nil }
	dataDirFn = func() string { return dataDir }
	scheduleRestartFn = func() error { return nil }
	t.Cleanup(func() {
		platformFn = oldPlatform
		runningVersionFn = oldVersion
		runningVersionHashFn = oldHash
		systemdManagedFn = oldSystemd
		selfUpgradeHookFn = oldHook
		executablePathFn = oldExe
		dataDirFn = oldDataDir
		scheduleRestartFn = oldRestart
	})
	return dataDir
}

func TestPrepareUpgradeStagesVerifiedRelease(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture := buildFixture(t, key, "wait-linux-amd64", []byte("new-binary-v86"))
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", fixture: fixture})
	resetStateForTest(t)
	dataDir := setupPrepareSeams(t, exe)

	var restarted atomic.Int32
	scheduleRestartFn = func() error {
		restarted.Add(1)
		return nil
	}

	result, err := PrepareUpgrade(context.Background(), "v0.1.86")
	if err != nil {
		t.Fatalf("PrepareUpgrade: %v", err)
	}
	if result.FromVersion != "0.1.85" || result.ToVersion != "v0.1.86" || !result.Restarting {
		t.Fatalf("unexpected result: %+v", result)
	}
	if restarted.Load() != 1 {
		t.Fatalf("expected restart scheduled once, got %d", restarted.Load())
	}
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	for _, name := range []string{
		"request.json",
		"wait-linux-amd64",
		"wait-linux-amd64.sig",
		releaseChecksumsAsset,
		releaseChecksumsAsset + ".sig",
	} {
		info, err := os.Stat(filepath.Join(staging, name))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("staged file %s missing/invalid: %v", name, err)
		}
	}
	status := GetStatus()
	if !status.UpgradeInProgress || status.UpgradeTargetVersion != "v0.1.86" || status.UpgradePhase != "restarting" {
		t.Fatalf("unexpected status after staging: %+v", status)
	}
	if !status.UpgradeSupported {
		t.Fatalf("expected upgrade_supported true, got %+v", status)
	}
}

func TestPrepareUpgradeRejectsNonSystemdAndHookMissing(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := buildFixture(t, newTestSigningKey(t), "wait-linux-amd64", []byte("bin"))
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", fixture: fixture})
	resetStateForTest(t)
	_ = setupPrepareSeams(t, exe)

	systemdManagedFn = func() bool { return false }
	if _, err := PrepareUpgrade(context.Background(), ""); !errors.Is(err, ErrSystemdUnavailable) {
		t.Fatalf("expected ErrSystemdUnavailable, got %v", err)
	}
	if msg := UserMessage(ErrSystemdUnavailable); !strings.Contains(msg, "systemd") {
		t.Fatalf("expected systemd guidance, got %q", msg)
	}
	status := GetStatus()
	if status.UpgradeSupported || status.UnsupportedReason == "" || status.UpgradeInProgress {
		t.Fatalf("unexpected status: %+v", status)
	}

	systemdManagedFn = func() bool { return true }
	selfUpgradeHookFn = func() bool { return false }
	if _, err := PrepareUpgrade(context.Background(), ""); !errors.Is(err, ErrSelfUpgradeHookNeeded) {
		t.Fatalf("expected ErrSelfUpgradeHookNeeded, got %v", err)
	}
}

func TestPrepareUpgradeRefusesDowngradeAndNonLatestTarget(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := buildFixture(t, newTestSigningKey(t), "wait-linux-amd64", []byte("bin"))
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", fixture: fixture})
	resetStateForTest(t)
	_ = setupPrepareSeams(t, exe)

	runningVersionFn = func() string { return "0.1.86" }
	if _, err := PrepareUpgrade(context.Background(), ""); !errors.Is(err, ErrAlreadyLatest) {
		t.Fatalf("expected ErrAlreadyLatest, got %v", err)
	}

	runningVersionFn = func() string { return "0.1.87" }
	if _, err := PrepareUpgrade(context.Background(), ""); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("expected ErrDowngrade for older latest, got %v", err)
	}

	runningVersionFn = func() string { return "0.1.85" }
	if _, err := PrepareUpgrade(context.Background(), "v0.1.84"); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("expected ErrDowngrade for requested older version, got %v", err)
	}
	if _, err := PrepareUpgrade(context.Background(), "v0.1.99"); !errors.Is(err, ErrTargetMismatch) {
		t.Fatalf("expected ErrTargetMismatch, got %v", err)
	}
}

func TestPrepareUpgradeRejectsTamperedDownloadedBinary(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture := buildFixture(t, key, "wait-linux-amd64", []byte("genuine-binary"))
	startReleaseServer(t, releaseServerOptions{
		latestTag:    "v0.1.86",
		fixture:      fixture,
		tamperBinary: func(data []byte) []byte { return append(data, byte('!')) },
	})
	resetStateForTest(t)
	dataDir := setupPrepareSeams(t, exe)
	restarted := false
	scheduleRestartFn = func() error { restarted = true; return nil }

	_, err := PrepareUpgrade(context.Background(), "")
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("expected ErrChecksum for tampered binary, got %v", err)
	}
	if restarted {
		t.Fatal("restart must not be scheduled after verification failure")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, upgradeStagingDirName)); !os.IsNotExist(statErr) {
		t.Fatalf("staging dir should be cleaned up, stat err=%v", statErr)
	}
	if status := GetStatus(); status.UpgradeInProgress {
		t.Fatalf("lock should be released after failure: %+v", status)
	}
}

func TestPrepareUpgradeConcurrencyLock(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture := buildFixture(t, key, "wait-linux-amd64", []byte("slow-binary"))
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	startReleaseServer(t, releaseServerOptions{
		latestTag:     "v0.1.86",
		fixture:       fixture,
		blockBinary:   release,
		binaryEntered: entered,
	})
	resetStateForTest(t)
	_ = setupPrepareSeams(t, exe)

	firstDone := make(chan error, 1)
	go func() {
		_, err := PrepareUpgrade(context.Background(), "")
		firstDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first upgrade did not reach binary download")
	}

	if _, err := PrepareUpgrade(context.Background(), ""); !errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("expected ErrUpgradeInProgress, got %v", err)
	}
	close(release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first PrepareUpgrade failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first PrepareUpgrade did not finish")
	}
}

func TestPrepareUpgradeRestartFailureReleasesLockAndCleansStaging(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wait-monitor")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture := buildFixture(t, key, "wait-linux-amd64", []byte("binary"))
	startReleaseServer(t, releaseServerOptions{latestTag: "v0.1.86", fixture: fixture})
	resetStateForTest(t)
	dataDir := setupPrepareSeams(t, exe)
	scheduleRestartFn = func() error { return errors.New("simulated restart failure") }

	_, err := PrepareUpgrade(context.Background(), "")
	if !errors.Is(err, ErrApplyFailed) {
		t.Fatalf("expected ErrApplyFailed, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, upgradeStagingDirName)); !os.IsNotExist(statErr) {
		t.Fatalf("staging dir should be removed after restart failure: %v", statErr)
	}
	if status := GetStatus(); status.UpgradeInProgress {
		t.Fatalf("lock should be released: %+v", status)
	}
}

func setupApplyFixture(t *testing.T, version string) (binPath string, dataDir string, fixture *testReleaseFixture) {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath = filepath.Join(binDir, "wait-monitor")
	if err := os.WriteFile(binPath, []byte("old-binary-v85"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir = filepath.Join(root, "data")
	key := newTestSigningKey(t)
	useTestSigningKey(t, key)
	fixture = buildFixture(t, key, "wait-linux-amd64", []byte("new-binary-v86-"+version))

	oldExe := executablePathFn
	oldPlatform := platformFn
	oldVersion := runningVersionFn
	oldDataDir := dataDirFn
	executablePathFn = func() (string, error) { return binPath, nil }
	platformFn = func() (string, string) { return "linux", "amd64" }
	runningVersionFn = func() string { return "0.1.85" }
	dataDirFn = func() string { return dataDir }
	t.Cleanup(func() {
		executablePathFn = oldExe
		platformFn = oldPlatform
		runningVersionFn = oldVersion
		dataDirFn = oldDataDir
	})
	return binPath, dataDir, fixture
}

func TestApplyStagedUpgradeAtomicReplaceBackupAndConfirm(t *testing.T) {
	binPath, dataDir, fixture := setupApplyFixture(t, "v0.1.86")
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	writeStagedFixture(t, staging, fixture, "v0.1.86")

	outcome, err := ApplyStagedUpgrade()
	if err != nil || outcome != OutcomeApplied {
		t.Fatalf("ApplyStagedUpgrade outcome=%s err=%v", outcome, err)
	}
	got, err := os.ReadFile(binPath)
	if err != nil || string(got) != string(fixture.binary) {
		t.Fatalf("binary not replaced: err=%v content=%q", err, string(got))
	}
	if info, err := os.Stat(binPath); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("new binary must be executable: info=%v err=%v", info, err)
	}
	backup, err := os.ReadFile(backupPathFor(binPath))
	if err != nil || string(backup) != "old-binary-v85" {
		t.Fatalf("backup missing or wrong: err=%v content=%q", err, string(backup))
	}
	if _, err := os.Stat(filepath.Join(dataDir, pendingMarkerName)); err != nil {
		t.Fatalf("pending marker missing after apply: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging dir not removed after apply: %v", err)
	}

	// Running service confirms startup: marker removed; next start cleans backup.
	ConfirmRunningUpgrade()
	if _, err := os.Stat(filepath.Join(dataDir, pendingMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("pending marker not removed after confirm: %v", err)
	}
	outcome, err = ApplyStagedUpgrade()
	if err != nil || outcome != OutcomeNone {
		t.Fatalf("idle apply outcome=%s err=%v", outcome, err)
	}
	if _, err := os.Stat(backupPathFor(binPath)); !os.IsNotExist(err) {
		t.Fatalf("stale backup not cleaned: %v", err)
	}
}

func TestApplyStagedUpgradeRejectsTamperedStagingWithoutTouchingBinary(t *testing.T) {
	binPath, dataDir, fixture := setupApplyFixture(t, "v0.1.86")
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	writeStagedFixture(t, staging, fixture, "v0.1.86")
	if err := os.WriteFile(filepath.Join(staging, fixture.assetName), []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}

	outcome, err := ApplyStagedUpgrade()
	if err == nil || outcome != OutcomeFailed {
		t.Fatalf("expected failure, outcome=%s err=%v", outcome, err)
	}
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("expected ErrChecksum, got %v", err)
	}
	got, _ := os.ReadFile(binPath)
	if string(got) != "old-binary-v85" {
		t.Fatalf("binary changed on rejected staging: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(dataDir, pendingMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("pending marker must not exist after rejection: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging dir should be removed after rejection: %v", err)
	}
}

func TestApplyStagedUpgradeRejectsDowngrade(t *testing.T) {
	binPath, dataDir, fixture := setupApplyFixture(t, "v0.1.84")
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	writeStagedFixture(t, staging, fixture, "v0.1.84")

	outcome, err := ApplyStagedUpgrade()
	if !errors.Is(err, ErrDowngrade) || outcome != OutcomeFailed {
		t.Fatalf("expected ErrDowngrade, outcome=%s err=%v", outcome, err)
	}
	got, _ := os.ReadFile(binPath)
	if string(got) != "old-binary-v85" {
		t.Fatalf("binary changed on downgrade attempt: %q", string(got))
	}
}

func TestApplyStagedUpgradeRollsBackUnconfirmedUpgrade(t *testing.T) {
	binPath, dataDir, fixture := setupApplyFixture(t, "v0.1.86")
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	writeStagedFixture(t, staging, fixture, "v0.1.86")

	if outcome, err := ApplyStagedUpgrade(); err != nil || outcome != OutcomeApplied {
		t.Fatalf("first apply outcome=%s err=%v", outcome, err)
	}
	// Simulate new binary failing to start: pending marker remains, next ExecStartPre rolls back.
	outcome, err := ApplyStagedUpgrade()
	if err != nil || outcome != OutcomeRolledBack {
		t.Fatalf("rollback outcome=%s err=%v", outcome, err)
	}
	got, _ := os.ReadFile(binPath)
	if string(got) != "old-binary-v85" {
		t.Fatalf("rollback did not restore old binary: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(dataDir, pendingMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("pending marker not cleared after rollback: %v", err)
	}
	if _, err := os.Stat(backupPathFor(binPath)); !os.IsNotExist(err) {
		t.Fatalf("backup not removed after rollback: %v", err)
	}
}

func TestApplyStagedUpgradeRestoresBackupWhenPostReplaceStepFails(t *testing.T) {
	binPath, dataDir, fixture := setupApplyFixture(t, "v0.1.86")
	staging := filepath.Join(dataDir, upgradeStagingDirName)
	writeStagedFixture(t, staging, fixture, "v0.1.86")

	// Force a failure after the binary rename to verify backup restoration.
	oldWriteMarker := writePendingMarkerFn
	writePendingMarkerFn = func(string, []byte) error { return errors.New("simulated marker write failure") }
	t.Cleanup(func() { writePendingMarkerFn = oldWriteMarker })

	outcome, err := ApplyStagedUpgrade()
	if outcome != OutcomeFailed || !errors.Is(err, ErrApplyFailed) {
		t.Fatalf("expected ErrApplyFailed, outcome=%s err=%v", outcome, err)
	}
	got, _ := os.ReadFile(binPath)
	if string(got) != "old-binary-v85" {
		t.Fatalf("previous binary was not restored after post-replace failure: %q", string(got))
	}
}
