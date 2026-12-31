package systemupdate

import (
	"errors"
	"fmt"
	"syscall"
)

// Sentinel errors let HTTP handlers map failures to stable status codes and
// user-facing guidance while the underlying cause stays in the service log.
var (
	ErrUnsupportedPlatform   = errors.New("unsupported platform")
	ErrSystemdUnavailable    = errors.New("systemd managed service required")
	ErrSelfUpgradeHookNeeded = errors.New("systemd self-upgrade hook missing")
	ErrUpgradeInProgress     = errors.New("upgrade already in progress")
	ErrInvalidVersion        = errors.New("invalid version")
	ErrAlreadyLatest         = errors.New("already at latest version")
	ErrDowngrade             = errors.New("downgrade refused")
	ErrTargetMismatch        = errors.New("target version is not the latest stable release")
	ErrReleaseNotFound       = errors.New("release not found")
	ErrAssetNotFound         = errors.New("release asset not found")
	ErrRateLimited           = errors.New("github api rate limited")
	ErrAccessDenied          = errors.New("github api access denied")
	ErrNetwork               = errors.New("network error")
	ErrInsecureURL           = errors.New("refusing to fetch non-https url")
	ErrUntrustedHost         = errors.New("refusing to fetch from untrusted host")
	ErrResponseTooLarge      = errors.New("response exceeds size limit")
	ErrSignature             = errors.New("signature verification failed")
	ErrChecksum              = errors.New("sha256 verification failed")
	ErrStagingInvalid        = errors.New("staged upgrade invalid")
	ErrDiskSpace             = errors.New("insufficient disk space")
	ErrPermission            = errors.New("permission denied")
	ErrApplyFailed           = errors.New("apply upgrade failed")
	ErrRollbackFailed        = errors.New("rollback upgrade failed")
)

// UserMessage returns a Chinese, actionable message safe to show in the admin panel.
func UserMessage(err error) string {
	switch {
	case errors.Is(err, ErrSystemdUnavailable):
		return "当前运行环境不是 systemd 管理的服务，无法在线升级（已拒绝以避免半升级）。请使用 install-wait.sh 手动升级。"
	case errors.Is(err, ErrSelfUpgradeHookNeeded):
		return "当前 systemd 服务尚未启用在线升级钩子（缺少 ExecStartPre）。请先运行一次新版 install-wait.sh 完成初始化后再试。"
	case errors.Is(err, ErrUnsupportedPlatform):
		return "当前平台不支持在线升级（仅支持 Linux amd64 / arm64）。"
	case errors.Is(err, ErrUpgradeInProgress):
		return "升级正在进行中，请稍候，不要重复操作。"
	case errors.Is(err, ErrAlreadyLatest):
		return "当前已是最新版本，无需升级。"
	case errors.Is(err, ErrDowngrade):
		return "禁止降级：目标版本不高于当前版本。"
	case errors.Is(err, ErrTargetMismatch):
		return "目标版本不是最新正式版本，请重新检查更新后再升级。"
	case errors.Is(err, ErrInvalidVersion):
		return "版本号格式无效，无法完成更新检查或升级。"
	case errors.Is(err, ErrRateLimited):
		return "GitHub 请求被限流，请稍后重试（可稍等数分钟后再次检查）。"
	case errors.Is(err, ErrAccessDenied):
		return "GitHub 拒绝访问更新仓库，请检查外网访问、代理设置或稍后重试。"
	case errors.Is(err, ErrReleaseNotFound):
		return "未找到可用的正式 Release，请稍后重试或确认发布仓库可访问。"
	case errors.Is(err, ErrAssetNotFound):
		return "最新 Release 缺少本平台升级文件或校验文件，请确认发布产物完整。"
	case errors.Is(err, ErrNetwork):
		return "网络连接失败：无法访问 GitHub 更新服务，请检查服务器网络、DNS 或代理设置后重试。"
	case errors.Is(err, ErrSignature), errors.Is(err, ErrChecksum):
		return "升级包校验失败（ECDSA 签名或 SHA-256 不匹配），已拒绝安装，当前服务未受影响。"
	case errors.Is(err, ErrDiskSpace):
		return "磁盘空间不足：请清理磁盘空间（建议至少保留 200MB 临时空间）后重试。"
	case errors.Is(err, ErrPermission):
		return "权限不足：无法写入升级暂存目录或替换二进制。请检查 systemd 单元配置与目录权限后重试。"
	case errors.Is(err, ErrRollbackFailed):
		return "升级失败且回滚旧版本未完成，请立即查看服务日志并手动恢复二进制。"
	case errors.Is(err, ErrApplyFailed), errors.Is(err, ErrStagingInvalid):
		return "应用升级失败，已尝试恢复备份，当前服务继续使用原版本；请查看服务日志。"
	default:
		return "在线升级失败，请查看服务日志后重试。"
	}
}

func mapPathError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return fmt.Errorf("%w: %v", ErrDiskSpace, err)
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EROFS):
		return fmt.Errorf("%w: %v", ErrPermission, err)
	default:
		return err
	}
}
