package admin

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/utils/secretstore"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// copyFile 复制单个文件到目标路径（会确保父目录存在）
func copyFile(srcPath, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("failed to create parent directory: %v", err)
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("failed to open source file: %v", err)
	}
	defer src.Close()

	dest, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("failed to create destination file: %v", err)
	}
	defer dest.Close()

	if _, err = io.Copy(dest, src); err != nil {
		return fmt.Errorf("failed to copy file: %v", err)
	}
	return nil
}

// copyDataToTempExcludingDB 将 ./data 下允许备份的静态资产（仅限 favicon.ico 与 theme/）
// 复制到临时目录，严格跳过符号链接与非白名单文件（backup.zip、cloudflared*、
// .wait-secrets.key、initial-admin-credentials.json 等）。review-2026-11-30 P2-5
func copyDataToTempExcludingDB(tempDir string) error {
	dataRoot := "./data"
	secretKeyPath, _ := filepath.Abs(secretstore.KeyFilePath())

	// 如果 data 目录不存在，视为无文件可复制
	if stat, err := os.Stat(dataRoot); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat data dir: %v", err)
	} else if !stat.IsDir() {
		return fmt.Errorf("%s is not a directory", dataRoot)
	}

	return filepath.Walk(dataRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dataRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// Never follow or pack symlinks.
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		name := info.Name()
		absolutePath, _ := filepath.Abs(p)
		if shouldExcludeBackupFile(absolutePath, name, secretKeyPath) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		relSlash := filepath.ToSlash(rel)
		if !isAllowlistedBackupDataPath(relSlash, info.IsDir()) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		dst := filepath.Join(tempDir, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFile(p, dst)
	})
}

func isAllowlistedBackupDataPath(relSlash string, isDir bool) bool {
	if relSlash == "favicon.ico" {
		return !isDir
	}
	if relSlash == "theme" {
		return isDir
	}
	if !strings.HasPrefix(relSlash, "theme/") {
		return false
	}
	rest := strings.TrimPrefix(relSlash, "theme/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 {
		return false
	}
	short := parts[0]
	if !isValidGitHubIdent(short) {
		return false
	}
	if len(parts) == 1 && !isDir {
		return false
	}
	return true
}

// initialAdminCredentialsFile 是首次初始化写入的明文管理员凭据文件名
// （cmd.InitialAdminCredentialsPath 的 basename）。备份/导出必须排除它：
// zip 条目不保留 0600 权限，"脱敏导出"的承诺是外发安全（review-2026-10-25 N05）。
const initialAdminCredentialsFile = "initial-admin-credentials.json"

func shouldExcludeBackupFile(absolutePath, name, secretKeyPath string) bool {
	if name == initialAdminCredentialsFile {
		return true
	}
	return name == ".wait-secrets.key" || (secretKeyPath != "" && absolutePath == secretKeyPath)
}

// backupSQLiteTo 使用 SQLite VACUUM INTO 将当前数据库一致性备份到指定路径
func backupSQLiteTo(destDBPath string) error {
	if err := os.MkdirAll(filepath.Dir(destDBPath), 0o755); err != nil {
		return fmt.Errorf("failed to create parent directory for db: %v", err)
	}

	db := dbcore.GetDBInstance()
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("failed to get underlying database connection: %v", err)
	}

	safePath := strings.ReplaceAll(destDBPath, "'", "''")
	vacuumSQL := fmt.Sprintf("VACUUM INTO '%s'", safePath)
	if _, err = sqlDB.Exec(vacuumSQL); err != nil {
		return fmt.Errorf("sqlite VACUUM INTO failed: %v", err)
	}
	return nil
}

// sanitizeBackupDatabase clears live administrator sessions from every
// downloadable database. A sanitized export additionally removes agent token
// hashes; a recoverable backup retains them so restored agents can reconnect.
func sanitizeBackupDatabase(destDBPath string, sanitizedExport bool) error {
	// 仅对 SQLite 副本脱敏（VACUUM INTO 产物已关闭，可安全打开）。
	dsn := fmt.Sprintf("file:%s?mode=rwc&_busy_timeout=5000", destDBPath)
	sanitizerDB, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		return fmt.Errorf("failed to open backup db for sanitization: %v", err)
	}
	defer func() {
		if sqlDB, dbErr := sanitizerDB.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
	}()

	// review-2026-09-20 R01/R02: remove secret bytes as well as logical values.
	// Keep the copy on one connection so secure_delete applies to every mutation.
	sqlDB, err := sanitizerDB.DB()
	if err != nil {
		return err
	}
	sqlDB.SetMaxOpenConns(1)
	if err := sanitizerDB.Exec("PRAGMA secure_delete = ON").Error; err != nil {
		return err
	}
	type redaction struct{ table, column, expression string }
	// message_sender_providers.addition、oidc_providers.addition 与 open_ai_relays.api_key_ciphertext
	// 一样，两种导出一律清空：这里装的是 secretstore 密文（历史上甚至是明文
	// 凭据），都不该离开服务器。恢复备份后需在后台重新填写 provider 凭据。
	// review-2026-11-30 P2-5
	rules := []redaction{
		{"open_ai_relays", "api_key_ciphertext", "''"},
		{"message_sender_providers", "addition", "'{}'"},
		{"oidc_providers", "addition", "'{}'"},
	}
	if sanitizedExport {
		rules = append(rules,
			redaction{"clients", "token", "'sha256:redacted-' || uuid"},
			redaction{"users", "passwd", "'!'"},
			redaction{"users", "sso_id", "''"},
			redaction{"users", "sso_type", "''"},
			redaction{"users", "two_factor", "''"},
		)
	}
	if err := sanitizerDB.Transaction(func(tx *gorm.DB) error {
		if tx.Migrator().HasTable("sessions") {
			if err := tx.Exec("DELETE FROM sessions").Error; err != nil {
				return err
			}
		}
		// review-2026-11-30 P2-5: clear audit/operational logs from sanitized exports
		// so client IPs and operational metadata do not leak externally.
		if sanitizedExport && tx.Migrator().HasTable("logs") {
			if err := tx.Exec("DELETE FROM logs").Error; err != nil {
				return err
			}
		}
		for _, rule := range rules {
			// Older backups may lack a table/column. Execution failures must not be ignored.
			if !tx.Migrator().HasTable(rule.table) || !tx.Migrator().HasColumn(rule.table, rule.column) {
				continue
			}
			if err := tx.Exec("UPDATE " + rule.table + " SET " + rule.column + " = " + rule.expression).Error; err != nil {
				return fmt.Errorf("redact %s.%s: %w", rule.table, rule.column, err)
			}
		}
		if sanitizedExport && tx.Migrator().HasTable("configs") {
			if err := tx.Exec(`UPDATE configs SET value = '""' WHERE key IN ('api_key', 'api_key_hash', 'auto_discovery_key', 'tempory_share_token')`).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE configs SET value = '0' WHERE key = 'tempory_share_token_expire_at'`).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("backup sanitization failed: %w", err)
	}
	// VACUUM rebuilds the already-sanitized copy and discards all freelist pages.
	if err := sanitizerDB.Exec("VACUUM").Error; err != nil {
		return fmt.Errorf("compact sanitized backup: %w", err)
	}

	return nil
}

// DownloadBackup 用于打包 ./data 目录及数据库文件为 zip 并通过 HTTP 下载
func DownloadBackup(c *gin.Context) {
	downloadBackup(c, false)
}

func DownloadSanitizedExport(c *gin.Context) {
	downloadBackup(c, true)
}

func downloadBackup(c *gin.Context, sanitizedExport bool) {
	// 1) 创建临时目录
	tempDir, err := os.MkdirTemp("", "wait-backup-*")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to prepare backup directory", err)
		return
	}
	defer os.RemoveAll(tempDir)

	// 2) 复制 ./data 下允许备份的资产到临时目录
	if err := copyDataToTempExcludingDB(tempDir); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to collect backup data", err)
		return
	}

	// 3) 处理数据库备份 -> 临时目录/wait.db
	destDB := filepath.Join(tempDir, "wait.db")
	dbFilePath := flags.DatabaseFile

	if flags.DatabaseType == "sqlite" || flags.DatabaseType == "" {
		if err := backupSQLiteTo(destDB); err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to back up database", err)
			return
		}
		if err := sanitizeBackupDatabase(destDB, sanitizedExport); err != nil {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to sanitize backup database", err)
			return
		}
	} else if dbFilePath != "" {
		// 非 sqlite 的情况：若配置了文件路径且存在，则直接复制（按用户需求仍然将名称固定为 wait.db）
		if _, err := os.Stat(dbFilePath); err == nil {
			if err := copyFile(dbFilePath, destDB); err != nil {
				api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to copy database file", err)
				return
			}
		} else if !os.IsNotExist(err) {
			api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to inspect database file", err)
			return
		}
	}

	// review-2026-09-20 R08: never offer a backup beyond restore capacity.
	if err := dbcore.ValidateBackupDirectory(tempDir); err != nil {
		api.RespondError(c, 422, err.Error())
		return
	}
	// 4) 开始写出 ZIP（以临时目录为根）
	prefix := "backup"
	if sanitizedExport {
		prefix = "sanitized-export"
	}
	backupFileName := fmt.Sprintf("%s-%d.zip", prefix, time.Now().UnixMicro())
	c.Writer.Header().Set("Content-Type", "application/zip")
	c.Writer.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", backupFileName))
	c.Writer.Header().Set("X-Wait-Backup-Kind", prefix)

	zipWriter := zip.NewWriter(c.Writer)
	defer zipWriter.Close()

	// 写入临时目录里的内容
	err = filepath.Walk(tempDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tempDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// zip 内路径统一正斜杠
		zipPath := filepath.ToSlash(rel)
		if info.IsDir() {
			_, err := zipWriter.CreateHeader(&zip.FileHeader{
				Name:     zipPath + "/",
				Method:   zip.Deflate,
				Modified: info.ModTime(),
			})
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		w, err := zipWriter.CreateHeader(&zip.FileHeader{
			Name:     zipPath,
			Method:   zip.Deflate,
			Modified: info.ModTime(),
		})
		if err != nil {
			return err
		}
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to archive backup contents", err)
		return
	}

	// 5) 追加备份标记文件（放在 zip 根目录）
	markupContent := "此文件为 wait 备份标记文件，请勿删除。\nThis is a wait backup markup file, please do not delete.\n\n备份时间 / Backup Time: " + time.Now().Format(time.RFC3339)
	markupWriter, err := zipWriter.CreateHeader(&zip.FileHeader{
		Name:     "wait-backup-markup",
		Method:   zip.Deflate,
		Modified: time.Now(),
	})
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create backup markup file", err)
		return
	}
	if _, err = markupWriter.Write([]byte(markupContent)); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to write backup markup file", err)
		return
	}
}
