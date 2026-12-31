package systemupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	logutil "github.com/wait/wait/utils/log"
)

const pendingMarkerSchema = "wait-monitor-upgrade-pending/v1"

// ApplyOutcome describes what ApplyStagedUpgrade did during service startup.
type ApplyOutcome string

const (
	OutcomeNone       ApplyOutcome = "none"
	OutcomeApplied    ApplyOutcome = "applied"
	OutcomeRolledBack ApplyOutcome = "rolled_back"
	OutcomeFailed     ApplyOutcome = "failed"
)

type pendingMarker struct {
	Schema       string `json:"schema"`
	Version      string `json:"version"`
	Asset        string `json:"asset"`
	BinarySHA256 string `json:"binary_sha256"`
}

func backupPathFor(exe string) string {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	return filepath.Join(dir, "."+base+".upgrade-backup")
}

// ApplyStagedUpgrade runs from the root ExecStartPre hook before the service
// starts. It validates the staged upgrade again, backs up the current binary,
// atomically replaces it, or rolls back a previously unconfirmed upgrade.
func ApplyStagedUpgrade() (ApplyOutcome, error) {
	exe, err := validateExecutablePath()
	if err != nil {
		return OutcomeFailed, err
	}
	markerPath := pendingMarkerPathFn()
	stagingDir := stagingDirFn()

	if _, err := os.Lstat(markerPath); err == nil {
		return rollbackPendingUpgrade(exe, markerPath, stagingDir)
	} else if !os.IsNotExist(err) {
		return OutcomeFailed, mapPathError(err)
	}

	info, err := os.Lstat(stagingDir)
	if os.IsNotExist(err) {
		cleanupStaleBackup(exe)
		return OutcomeNone, nil
	}
	if err != nil {
		return OutcomeFailed, mapPathError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		_ = os.RemoveAll(stagingDir)
		return OutcomeFailed, fmt.Errorf("%w: staging path is not a directory", ErrStagingInvalid)
	}

	outcome, applyErr := applyStagedUpgradeDir(exe, stagingDir)
	// Always remove staging so an invalid/failed request does not block every
	// subsequent service start with the same error.
	if err := os.RemoveAll(stagingDir); err != nil {
		logutil.Warn("SYSTEM_UPDATE", "failed to clean upgrade staging directory",
			slog.String("path", stagingDir), slog.String("error", err.Error()))
	}
	if applyErr != nil {
		logutil.Error("SYSTEM_UPDATE", "staged upgrade failed; keeping current binary",
			slog.String("error", applyErr.Error()))
		return OutcomeFailed, applyErr
	}
	logutil.Info("SYSTEM_UPDATE", "staged upgrade applied", slog.String("outcome", string(outcome)))
	return outcome, nil
}

func applyStagedUpgradeDir(exe, stagingDir string) (ApplyOutcome, error) {
	requestPath := filepath.Join(stagingDir, stagedRequestFile)
	requestData, err := readRegularFileLimited(requestPath, 64<<10)
	if err != nil {
		return OutcomeFailed, fmt.Errorf("%w: read upgrade request: %v", ErrStagingInvalid, err)
	}
	var request stagedRequest
	if err := json.Unmarshal(requestData, &request); err != nil {
		return OutcomeFailed, fmt.Errorf("%w: parse upgrade request: %v", ErrStagingInvalid, err)
	}
	if request.Schema != stagedRequestSchema {
		return OutcomeFailed, fmt.Errorf("%w: unsupported request schema %q", ErrStagingInvalid, request.Schema)
	}
	assetName, err := supportedAssetName()
	if err != nil {
		return OutcomeFailed, err
	}
	if request.Asset != assetName {
		return OutcomeFailed, fmt.Errorf("%w: asset %q does not match platform asset %q", ErrStagingInvalid, request.Asset, assetName)
	}
	targetVersion, err := parseStableMainTag(request.Version)
	if err != nil {
		return OutcomeFailed, fmt.Errorf("%w: invalid target version %q", ErrStagingInvalid, request.Version)
	}
	currentVersion, err := parseRunningVersion(runningVersionFn())
	if err != nil {
		return OutcomeFailed, err
	}
	if targetVersion.Compare(currentVersion) <= 0 {
		return OutcomeFailed, fmt.Errorf("%w: target %s is not newer than running %s", ErrDowngrade, request.Version, runningVersionFn())
	}

	binarySHA, err := verifyReleaseArtifactsDir(stagingDir, assetName)
	if err != nil {
		return OutcomeFailed, err
	}
	if strings.TrimSpace(request.BinarySHA256) != "" && !strings.EqualFold(request.BinarySHA256, binarySHA) {
		return OutcomeFailed, fmt.Errorf("%w: request digest does not match signed binary digest", ErrChecksum)
	}

	if err := applyStagedBinary(exe, filepath.Join(stagingDir, assetName), binarySHA, request); err != nil {
		return OutcomeFailed, err
	}
	return OutcomeApplied, nil
}

func applyStagedBinary(exe, stagedBinaryPath, expectedSHA string, request stagedRequest) error {
	info, err := os.Lstat(exe)
	if err != nil {
		return fmt.Errorf("%w: stat current binary: %v", ErrApplyFailed, mapPathError(err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: target binary path must be a regular non-symlink file", ErrStagingInvalid)
	}
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	newMode := info.Mode().Perm() & 0o755
	if newMode&0o111 == 0 {
		newMode = 0o755
	}
	backupPath := backupPathFor(exe)

	// 1. Backup the current binary into the same directory (same filesystem).
	if err := copyFileAtomic(exe, backupPath, info.Mode().Perm()); err != nil {
		return fmt.Errorf("%w: backup current binary: %v", ErrApplyFailed, mapPathError(err))
	}

	// 2. Copy the verified staged binary into a private temp file in the target directory.
	newTemp, newSHA, err := copyStagedBinaryToTemp(stagedBinaryPath, dir, base, newMode)
	if err != nil {
		_ = os.Remove(backupPath)
		return err
	}
	if !strings.EqualFold(newSHA, expectedSHA) {
		_ = os.Remove(newTemp)
		_ = os.Remove(backupPath)
		return fmt.Errorf("%w: copied binary digest mismatch", ErrChecksum)
	}

	// 3. Atomically replace the target path. On POSIX, rename over a running
	// executable is allowed and the old process keeps its original inode.
	if err := os.Rename(newTemp, exe); err != nil {
		_ = os.Remove(newTemp)
		_ = os.Remove(backupPath)
		return fmt.Errorf("%w: replace binary: %v", ErrApplyFailed, mapPathError(err))
	}

	// 4. Mark the new binary unconfirmed. If it never reaches a successful
	// listen, the next ExecStartPre rolls back to the backup automatically.
	marker := pendingMarker{Schema: pendingMarkerSchema, Version: request.Version, Asset: request.Asset, BinarySHA256: expectedSHA}
	markerData, err := json.Marshal(marker)
	if err != nil {
		return rollbackAfterApplyFailure(exe, backupPath, fmt.Errorf("%w: marshal pending marker: %v", ErrApplyFailed, err))
	}
	markerPath := pendingMarkerPathFn()
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o700); err != nil {
		return rollbackAfterApplyFailure(exe, backupPath, fmt.Errorf("%w: prepare marker dir: %v", ErrApplyFailed, mapPathError(err)))
	}
	if err := writePendingMarkerFn(markerPath, append(markerData, '\n')); err != nil {
		return rollbackAfterApplyFailure(exe, backupPath, fmt.Errorf("%w: write pending marker: %v", ErrApplyFailed, mapPathError(err)))
	}

	logutil.Info("SYSTEM_UPDATE", "replaced wait-monitor binary",
		slog.String("binary", exe),
		slog.String("version", request.Version),
		slog.String("backup", backupPath),
		slog.String("sha256", expectedSHA),
	)
	return nil
}

func rollbackAfterApplyFailure(exe, backupPath string, cause error) error {
	logutil.Error("SYSTEM_UPDATE", "post-replace step failed; restoring previous binary",
		slog.String("error", cause.Error()))
	if restoreErr := restoreBackupAtomic(exe, backupPath); restoreErr != nil {
		return fmt.Errorf("%w: %v (rollback error: %v)", ErrRollbackFailed, cause, restoreErr)
	}
	_ = os.Remove(backupPath)
	return fmt.Errorf("%w: %v (previous binary restored)", ErrApplyFailed, cause)
}

func copyFileAtomic(srcPath, destPath string, mode os.FileMode) error {
	dir := filepath.Dir(destPath)
	base := filepath.Base(destPath)
	tmp, err := os.CreateTemp(dir, "."+base+"-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	src, err := openRegularNoFollow(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := io.Copy(tmp, src); err != nil {
		return mapPathError(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return mapPathError(err)
	}
	if err := tmp.Sync(); err != nil {
		return mapPathError(err)
	}
	if err := tmp.Close(); err != nil {
		return mapPathError(err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return mapPathError(err)
	}
	cleanup = false
	return nil
}

func copyStagedBinaryToTemp(srcPath, destDir, destBase string, mode os.FileMode) (string, string, error) {
	tmp, err := os.CreateTemp(destDir, "."+destBase+"-new-*")
	if err != nil {
		return "", "", fmt.Errorf("%w: create temp binary: %v", ErrApplyFailed, mapPathError(err))
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	src, err := openRegularNoFollow(srcPath)
	if err != nil {
		return "", "", fmt.Errorf("%w: open staged binary: %v", ErrStagingInvalid, mapPathError(err))
	}
	defer src.Close()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(src, maxMonitorBinaryBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("%w: copy staged binary: %v", ErrApplyFailed, mapPathError(err))
	}
	if written <= 0 || written > maxMonitorBinaryBytes {
		return "", "", fmt.Errorf("%w: invalid staged binary size %d", ErrStagingInvalid, written)
	}
	if err := tmp.Chmod(mode); err != nil {
		return "", "", fmt.Errorf("%w: chmod new binary: %v", ErrApplyFailed, mapPathError(err))
	}
	if err := tmp.Sync(); err != nil {
		return "", "", fmt.Errorf("%w: sync new binary: %v", ErrApplyFailed, mapPathError(err))
	}
	if err := tmp.Close(); err != nil {
		return "", "", fmt.Errorf("%w: close new binary: %v", ErrApplyFailed, mapPathError(err))
	}
	cleanup = false
	return tmpPath, hex.EncodeToString(hasher.Sum(nil)), nil
}

func openRegularNoFollow(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular non-symlink file", filepath.Base(path))
	}
	return os.Open(path)
}

func restoreBackupAtomic(exe, backupPath string) error {
	info, err := os.Lstat(backupPath)
	if err != nil {
		return mapPathError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("backup %s is not a regular file", backupPath)
	}
	mode := info.Mode().Perm() & 0o755
	if mode&0o111 == 0 {
		mode = 0o755
	}
	return copyFileAtomic(backupPath, exe, mode)
}

func rollbackPendingUpgrade(exe, markerPath, stagingDir string) (ApplyOutcome, error) {
	backupPath := backupPathFor(exe)
	if _, err := os.Lstat(backupPath); err != nil {
		_ = os.Remove(markerPath)
		_ = os.RemoveAll(stagingDir)
		if os.IsNotExist(err) {
			return OutcomeFailed, fmt.Errorf("%w: backup binary missing", ErrRollbackFailed)
		}
		return OutcomeFailed, fmt.Errorf("%w: stat backup binary: %v", ErrRollbackFailed, mapPathError(err))
	}
	if err := restoreBackupAtomic(exe, backupPath); err != nil {
		return OutcomeFailed, fmt.Errorf("%w: restore backup binary: %v", ErrRollbackFailed, err)
	}
	_ = os.Remove(markerPath)
	_ = os.Remove(backupPath)
	_ = os.RemoveAll(stagingDir)
	logutil.Warn("SYSTEM_UPDATE", "previous upgrade did not confirm startup; restored previous binary",
		slog.String("binary", exe))
	return OutcomeRolledBack, nil
}

func cleanupStaleBackup(exe string) {
	backupPath := backupPathFor(exe)
	if info, err := os.Lstat(backupPath); err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		if err := os.Remove(backupPath); err == nil {
			logutil.Info("SYSTEM_UPDATE", "removed stale upgrade backup", slog.String("path", backupPath))
		}
	}
}

// ConfirmRunningUpgrade is called after the HTTP listener starts successfully.
// It clears the pending marker created by ApplyStagedUpgrade so a later
// restart does not roll back a healthy upgraded binary.
func ConfirmRunningUpgrade() {
	markerPath := pendingMarkerPathFn()
	data, err := os.ReadFile(markerPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logutil.Error("SYSTEM_UPDATE", "failed to read pending upgrade marker",
			slog.String("error", err.Error()))
		return
	}
	var marker pendingMarker
	if err := json.Unmarshal(data, &marker); err == nil && marker.Version != "" {
		if current := strings.TrimSpace(runningVersionFn()); current != "" &&
			strings.TrimPrefix(current, "v") != strings.TrimPrefix(marker.Version, "v") {
			logutil.Warn("SYSTEM_UPDATE", "running version does not match pending upgrade marker",
				slog.String("current", current), slog.String("pending", marker.Version))
		}
	}
	if err := os.Remove(markerPath); err != nil {
		logutil.Error("SYSTEM_UPDATE", "failed to confirm upgrade (remove pending marker)",
			slog.String("error", err.Error()))
		return
	}
	logutil.Info("SYSTEM_UPDATE", "upgrade confirmed by running service",
		slog.String("version", runningVersionFn()))
}
