package admin

import (
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/dbcore"
)

// 只有一个备份恢复操作在进行
var restoreMutex sync.Mutex
var scheduleBackupRestoreRestart = func() {
	go func() {
		log.Println("Backup uploaded, restarting service in 2 seconds to apply on startup...")
		time.Sleep(2 * time.Second)
		// 发送 SIGTERM 触发优雅关闭，而不是直接 os.Exit
		syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	}()
}

const maxBackupUploadSize = 600 << 20 // compressed ZIP budget includes overhead above 512 MiB restore capacity

// UploadBackup 用于接收上传的备份文件并将其内容恢复到原始位置
func UploadBackup(c *gin.Context) {
	// 尝试获取锁，如果已有恢复操作在进行，则立即返回错误
	if !restoreMutex.TryLock() {
		api.RespondError(c, http.StatusConflict, "Another restore operation is already in progress")
		return
	}
	defer restoreMutex.Unlock()

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBackupUploadSize)

	// 获取上传的文件
	file, header, err := c.Request.FormFile("backup")
	if err != nil {
		// review-2026-11-30 P2-5: avoid leaking internal error details to clients.
		api.RespondErrorInternal(c, http.StatusBadRequest, "Failed to read uploaded backup file", err)
		return
	}
	defer file.Close()

	// 检查文件是否为zip格式
	if !strings.HasSuffix(strings.ToLower(header.Filename), ".zip") {
		api.RespondError(c, http.StatusBadRequest, "Uploaded file must be a ZIP archive")
		return
	}

	// 确保data目录存在
	if err := os.MkdirAll("./data", 0o700); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to prepare data directory", err)
		return
	}

	// 创建临时文件保存上传的zip（先校验，再落地到固定位置）
	tempFile, err := os.CreateTemp("", "backup-upload-*.zip")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create temporary backup file", err)
		return
	}
	tempFilePath := tempFile.Name()
	defer os.Remove(tempFilePath) // 确保临时文件最终被删除

	// 将上传的文件内容复制到临时文件
	_, err = io.Copy(tempFile, file)
	if err != nil {
		tempFile.Close()
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to save uploaded backup file", err)
		return
	}
	tempFile.Close() // 关闭文件以便后续操作

	if err := dbcore.PreflightBackupArchive(tempFilePath); err != nil {
		// 保留原始 message：ValidateBackupArchive 返回的是用户可见的业务校验反馈
		//（如 "missing wait.db"），用户上传不合规 zip 时需要知道具体原因，
		// 不属于内部信息泄露范畴，不走 RespondErrorInternal 脱敏。
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	// 将校验通过的临时文件移动到固定路径 ./data/backup.zip
	finalPath := filepath.Join(".", "data", "backup.zip")
	// 如存在旧文件，先删除
	_ = os.Remove(finalPath)
	if err := os.Rename(tempFilePath, finalPath); err != nil {
		// fallback：拷贝
		in, err2 := os.Open(tempFilePath)
		if err2 != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to prepare backup file", err2)
			return
		}
		defer in.Close()
		out, err2 := os.OpenFile(finalPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err2 != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create target backup file", err2)
			return
		}
		if _, err2 = io.Copy(out, in); err2 != nil {
			out.Close()
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to write target backup file", err2)
			return
		}
		out.Close()
	}

	// 返回：已保存备份，重启后将自动恢复
	c.JSON(http.StatusOK, gin.H{
		"status":  "success",
		"message": "Backup uploaded successfully. The service will restart and apply the backup.",
		"path":    "./data/backup.zip",
	})

	scheduleBackupRestoreRestart()
}
