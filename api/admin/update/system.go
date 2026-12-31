package update

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/systemupdate"
)

// Seams for handler unit tests.
var (
	systemUpdateStatusFn  = systemupdate.GetStatus
	systemUpdateCheckFn   = systemupdate.CheckForUpdate
	systemUpdatePrepareFn = systemupdate.PrepareUpgrade
)

func GetSystemUpdateStatus(c *gin.Context) {
	api.RespondSuccess(c, systemUpdateStatusFn())
}

func CheckSystemUpdate(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	result, err := systemUpdateCheckFn(ctx)
	if err != nil {
		logutil.Warn("SYSTEM_UPDATE", "update check failed",
			slog.String("error", err.Error()),
			slog.String("path", c.Request.URL.Path),
		)
		api.RespondError(c, systemUpdateHTTPStatus(err), systemupdate.UserMessage(err))
		return
	}
	api.RespondSuccess(c, result)
}

func UpgradeSystem(c *gin.Context) {
	// High-risk host operation: never allow a static API key to trigger it.
	if api.IsAPIKeyRequest(c) {
		api.RespondError(c, http.StatusForbidden, "系统升级需要使用管理员登录会话，不能使用 API Key。")
		return
	}
	actor := api.RequesterUUIDFromContext(c)
	if actor == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req struct {
		Version string `json:"version"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			api.RespondError(c, http.StatusBadRequest, "请求参数格式无效，请刷新页面后重试。")
			return
		}
	}

	logutil.Info("SYSTEM_UPDATE", "system upgrade requested",
		slog.String("actor", actor),
		slog.String("requested_version", req.Version),
	)
	// Download/verification may take minutes; do not abort on a browser disconnect.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	result, err := systemUpdatePrepareFn(ctx, req.Version)
	if err != nil {
		logutil.Error("SYSTEM_UPDATE", "system upgrade request failed",
			slog.String("actor", actor),
			slog.String("requested_version", req.Version),
			slog.String("error", err.Error()),
		)
		auditlog.Log(c.ClientIP(), actor, "system upgrade failed: "+systemupdate.UserMessage(err), "warn")
		api.RespondError(c, systemUpdateHTTPStatus(err), systemupdate.UserMessage(err))
		return
	}
	logutil.Info("SYSTEM_UPDATE", "system upgrade staged; restarting service",
		slog.String("actor", actor),
		slog.String("from_version", result.FromVersion),
		slog.String("to_version", result.ToVersion),
	)
	auditlog.Log(c.ClientIP(), actor, "staged system upgrade to "+result.ToVersion+"; restarting", "warn")
	api.RespondSuccess(c, result)
}

func systemUpdateHTTPStatus(err error) int {
	switch {
	case errors.Is(err, systemupdate.ErrUpgradeInProgress), errors.Is(err, systemupdate.ErrAlreadyLatest):
		return http.StatusConflict
	case errors.Is(err, systemupdate.ErrInvalidVersion),
		errors.Is(err, systemupdate.ErrDowngrade),
		errors.Is(err, systemupdate.ErrTargetMismatch),
		errors.Is(err, systemupdate.ErrUnsupportedPlatform),
		errors.Is(err, systemupdate.ErrSystemdUnavailable),
		errors.Is(err, systemupdate.ErrSelfUpgradeHookNeeded):
		return http.StatusBadRequest
	case errors.Is(err, systemupdate.ErrPermission):
		return http.StatusForbidden
	case errors.Is(err, systemupdate.ErrRateLimited):
		return http.StatusTooManyRequests
	case errors.Is(err, systemupdate.ErrDiskSpace):
		return http.StatusInsufficientStorage
	case errors.Is(err, systemupdate.ErrNetwork),
		errors.Is(err, systemupdate.ErrReleaseNotFound),
		errors.Is(err, systemupdate.ErrAssetNotFound),
		errors.Is(err, systemupdate.ErrAccessDenied):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}
