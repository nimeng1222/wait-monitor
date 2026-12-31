package systemupdate

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wait/wait/utils"
	logutil "github.com/wait/wait/utils/log"
)

const (
	upgradeStagingDirName = ".system-upgrade"
	pendingMarkerName     = ".system-upgrade.pending"
)

var (
	// Test seams: production values are replaced in tests and restored with t.Cleanup.
	runningVersionFn     = func() string { return utils.CurrentVersion }
	runningVersionHashFn = func() string { return utils.VersionHash }
	platformFn           = func() (string, string) { return runtime.GOOS, runtime.GOARCH }
	systemdManagedFn     = defaultSystemdManaged
	selfUpgradeHookFn    = defaultSelfUpgradeHookEnabled
	executablePathFn     = os.Executable
	scheduleRestartFn    = defaultScheduleRestart

	dataDirFn = func() string {
		return filepath.Join(".", "data")
	}
	stagingDirFn = func() string {
		return filepath.Join(dataDirFn(), upgradeStagingDirName)
	}
	pendingMarkerPathFn = func() string {
		return filepath.Join(dataDirFn(), pendingMarkerName)
	}
	writePendingMarkerFn = func(path string, data []byte) error {
		return writeSyncedFile(path, data, 0o644)
	}
	restartDelay = time.Second
)

// UpdateStatus is returned by GET /api/admin/update/system.
type UpdateStatus struct {
	CurrentVersion       string `json:"current_version"`
	BuildHash            string `json:"build_hash"`
	SystemdManaged       bool   `json:"systemd_managed"`
	UpgradeSupported     bool   `json:"upgrade_supported"`
	UnsupportedReason    string `json:"unsupported_reason,omitempty"`
	UpgradeInProgress    bool   `json:"upgrade_in_progress"`
	UpgradeTargetVersion string `json:"upgrade_target_version,omitempty"`
	UpgradePhase         string `json:"upgrade_phase,omitempty"`
}

var (
	stateMu             sync.Mutex
	upgradeInProgress   bool
	upgradeTarget       string
	upgradePhase        string
	restartScheduleOnce sync.Once
)

func defaultSystemdManaged() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if strings.TrimSpace(os.Getenv("INVOCATION_ID")) == "" {
		return false
	}
	info, err := os.Stat("/run/systemd/system")
	return err == nil && info.IsDir()
}

func defaultSelfUpgradeHookEnabled() bool {
	return strings.TrimSpace(os.Getenv("WAIT_MONITOR_SELF_UPGRADE")) == "1"
}

func supportedAssetName() (string, error) {
	goos, goarch := platformFn()
	if goos != "linux" {
		return "", fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, goos, goarch)
	}
	switch goarch {
	case "amd64", "arm64":
		return "wait-linux-" + goarch, nil
	default:
		return "", fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, goos, goarch)
	}
}

func validateExecutablePath() (string, error) {
	exe, err := executablePathFn()
	if err != nil {
		return "", fmt.Errorf("%w: resolve executable: %v", ErrApplyFailed, err)
	}
	info, err := os.Lstat(exe)
	if err != nil {
		return "", fmt.Errorf("%w: stat executable: %v", ErrApplyFailed, mapPathError(err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: executable path must be a regular non-symlink file", ErrApplyFailed)
	}
	return exe, nil
}

func upgradePreflightError() error {
	if _, err := supportedAssetName(); err != nil {
		return err
	}
	if !systemdManagedFn() {
		return ErrSystemdUnavailable
	}
	if !selfUpgradeHookFn() {
		return ErrSelfUpgradeHookNeeded
	}
	if _, err := validateExecutablePath(); err != nil {
		return err
	}
	return nil
}

// GetStatus returns current version and upgrade capability state.
func GetStatus() UpdateStatus {
	stateMu.Lock()
	inProgress := upgradeInProgress
	target := upgradeTarget
	phase := upgradePhase
	stateMu.Unlock()

	st := UpdateStatus{
		CurrentVersion:       strings.TrimSpace(runningVersionFn()),
		BuildHash:            strings.TrimSpace(runningVersionHashFn()),
		SystemdManaged:       systemdManagedFn(),
		UpgradeInProgress:    inProgress,
		UpgradeTargetVersion: target,
		UpgradePhase:         phase,
	}
	if err := upgradePreflightError(); err != nil {
		st.UpgradeSupported = false
		st.UnsupportedReason = UserMessage(err)
	} else {
		st.UpgradeSupported = true
	}
	return st
}

func beginUpgrade() bool {
	stateMu.Lock()
	defer stateMu.Unlock()
	if upgradeInProgress {
		return false
	}
	upgradeInProgress = true
	upgradeTarget = ""
	upgradePhase = "checking"
	return true
}

func setUpgradeTarget(target string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	upgradeTarget = target
}

func setUpgradePhase(phase string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	upgradePhase = phase
}

func clearUpgradeState() {
	stateMu.Lock()
	defer stateMu.Unlock()
	upgradeInProgress = false
	upgradeTarget = ""
	upgradePhase = ""
}

func defaultScheduleRestart() error {
	restartScheduleOnce.Do(func() {
		go func() {
			time.Sleep(restartDelay)
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				logutil.Errorf("SYSTEM_UPDATE", "failed to send SIGTERM to self for restart: %v", err)
			}
		}()
	})
	return nil
}
