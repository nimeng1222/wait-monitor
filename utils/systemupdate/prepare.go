package systemupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	logutil "github.com/wait/wait/utils/log"
)

const (
	stagedRequestSchema = "wait-monitor-upgrade/v1"
	stagedRequestFile   = "request.json"
)

type stagedRequest struct {
	Schema       string `json:"schema"`
	Version      string `json:"version"`
	Asset        string `json:"asset"`
	BinarySHA256 string `json:"binary_sha256"`
	PreparedAt   string `json:"prepared_at,omitempty"`
}

// CheckResult is returned by GET /api/admin/update/system/check.
type CheckResult struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	HasUpdate      bool   `json:"has_update"`
	ReleaseURL     string `json:"release_url,omitempty"`
	PublishedAt    string `json:"published_at,omitempty"`
}

// UpgradeResult is returned by POST /api/admin/update/system/upgrade.
type UpgradeResult struct {
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
	Restarting  bool   `json:"restarting"`
}

// CheckForUpdate queries the latest formal wait-monitor release and compares
// it with the running version. Drafts, prereleases and agent-v* releases are
// ignored.
func CheckForUpdate(ctx context.Context) (*CheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	currentRaw := strings.TrimSpace(runningVersionFn())
	currentVersion, err := parseRunningVersion(currentRaw)
	if err != nil {
		return nil, err
	}
	releases, err := fetchReleases(ctx)
	if err != nil {
		return nil, err
	}
	latest, ok, err := selectLatestStableRelease(releases)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrReleaseNotFound
	}
	latestVersion, err := parseStableMainTag(latest.TagName)
	if err != nil {
		return nil, err
	}
	return &CheckResult{
		CurrentVersion: currentRaw,
		LatestVersion:  latest.TagName,
		HasUpdate:      latestVersion.Compare(currentVersion) > 0,
		ReleaseURL:     latest.HTMLURL,
		PublishedAt:    latest.PublishedAt,
	}, nil
}

// PrepareUpgrade downloads and verifies the release into a private staging
// directory under the service data directory, then asks systemd to restart.
// The root ExecStartPre hook (ApplyStagedUpgrade) performs the privileged
// backup/atomic replacement and rolled-back-on-failure apply on restart.
func PrepareUpgrade(ctx context.Context, requestedVersion string) (*UpgradeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !beginUpgrade() {
		return nil, ErrUpgradeInProgress
	}
	succeeded := false
	var stagingDir string
	defer func() {
		if !succeeded {
			if stagingDir != "" {
				_ = os.RemoveAll(stagingDir)
			}
			clearUpgradeState()
		}
	}()

	assetName, err := supportedAssetName()
	if err != nil {
		return nil, err
	}
	if err := upgradePreflightError(); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(pendingMarkerPathFn()); err == nil {
		return nil, ErrUpgradeInProgress
	}

	currentRaw := strings.TrimSpace(runningVersionFn())
	currentVersion, err := parseRunningVersion(currentRaw)
	if err != nil {
		return nil, err
	}

	setUpgradePhase("checking")
	logutil.Info("SYSTEM_UPDATE", "checking latest wait-monitor release",
		slog.String("current_version", currentRaw))
	releases, err := fetchReleases(ctx)
	if err != nil {
		logutil.Error("SYSTEM_UPDATE", "failed to fetch releases", slog.String("error", err.Error()))
		return nil, err
	}
	latest, ok, err := selectLatestStableRelease(releases)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrReleaseNotFound
	}
	latestVersion, err := parseStableMainTag(latest.TagName)
	if err != nil {
		return nil, err
	}
	setUpgradeTarget(latest.TagName)

	if strings.TrimSpace(requestedVersion) != "" {
		normalized, err := normalizeTargetTag(requestedVersion)
		if err != nil {
			return nil, err
		}
		if normalized != latest.TagName {
			comparison, err := CompareVersions(normalized, currentRaw)
			if err == nil && comparison <= 0 {
				return nil, fmt.Errorf("%w: requested %s, current %s", ErrDowngrade, normalized, currentRaw)
			}
			return nil, fmt.Errorf("%w: requested %s, latest %s", ErrTargetMismatch, normalized, latest.TagName)
		}
	}
	if latestVersion.Compare(currentVersion) == 0 {
		return nil, ErrAlreadyLatest
	}
	if latestVersion.Compare(currentVersion) < 0 {
		return nil, fmt.Errorf("%w: latest %s is older than current %s", ErrDowngrade, latest.TagName, currentRaw)
	}

	requiredAssets := []string{
		assetName,
		assetName + signatureAssetSuffix,
		releaseChecksumsAsset,
		releaseChecksumsAsset + signatureAssetSuffix,
	}
	urls := make(map[string]string, len(requiredAssets))
	for _, name := range requiredAssets {
		asset, found := latest.findAsset(name)
		if !found || strings.TrimSpace(asset.BrowserDownloadURL) == "" {
			return nil, fmt.Errorf("%w: missing %s in %s", ErrAssetNotFound, name, latest.TagName)
		}
		urls[name] = asset.BrowserDownloadURL
	}

	stagingDir = stagingDirFn()
	if err := os.RemoveAll(stagingDir); err != nil {
		return nil, mapPathError(err)
	}
	if err := os.MkdirAll(filepath.Dir(stagingDir), 0o700); err != nil {
		return nil, mapPathError(err)
	}
	if err := os.Mkdir(stagingDir, 0o700); err != nil {
		return nil, mapPathError(err)
	}
	if err := os.Chmod(stagingDir, 0o700); err != nil {
		return nil, mapPathError(err)
	}

	setUpgradePhase("downloading")
	logutil.Info("SYSTEM_UPDATE", "downloading verified upgrade artifacts",
		slog.String("version", latest.TagName), slog.String("asset", assetName))
	downloads := []struct {
		name     string
		maxBytes int64
	}{
		{name: releaseChecksumsAsset, maxBytes: maxChecksumsBytes},
		{name: releaseChecksumsAsset + signatureAssetSuffix, maxBytes: maxSignatureBytes},
		{name: assetName, maxBytes: maxMonitorBinaryBytes},
		{name: assetName + signatureAssetSuffix, maxBytes: maxSignatureBytes},
	}
	for _, item := range downloads {
		dest := filepath.Join(stagingDir, item.name)
		if err := downloadAssetToFile(ctx, urls[item.name], dest, item.maxBytes); err != nil {
			logutil.Error("SYSTEM_UPDATE", "failed to download upgrade artifact",
				slog.String("asset", item.name), slog.String("error", err.Error()))
			return nil, err
		}
	}

	setUpgradePhase("verifying")
	binarySHA, err := verifyReleaseArtifactsDir(stagingDir, assetName)
	if err != nil {
		logutil.Error("SYSTEM_UPDATE", "upgrade artifact verification failed",
			slog.String("version", latest.TagName), slog.String("error", err.Error()))
		return nil, err
	}

	request := stagedRequest{
		Schema:       stagedRequestSchema,
		Version:      latest.TagName,
		Asset:        assetName,
		BinarySHA256: binarySHA,
		PreparedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	requestData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal upgrade request: %w", err)
	}
	requestPath := filepath.Join(stagingDir, stagedRequestFile)
	if err := writeSyncedFile(requestPath, append(requestData, '\n'), 0o600); err != nil {
		return nil, mapPathError(err)
	}

	logutil.Info("SYSTEM_UPDATE", "upgrade staged and verified; scheduling restart",
		slog.String("from_version", currentRaw),
		slog.String("to_version", latest.TagName),
		slog.String("sha256", binarySHA),
	)
	setUpgradePhase("restarting")
	if err := scheduleRestartFn(); err != nil {
		logutil.Error("SYSTEM_UPDATE", "failed to schedule restart",
			slog.String("error", err.Error()))
		return nil, fmt.Errorf("%w: schedule restart: %v", ErrApplyFailed, err)
	}
	succeeded = true
	return &UpgradeResult{
		FromVersion: currentRaw,
		ToVersion:   latest.TagName,
		Restarting:  true,
	}, nil
}

func writeSyncedFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}
