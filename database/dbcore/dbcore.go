package dbcore

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/models"
	logutil "github.com/wait/wait/utils/log"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	backupRestoreMaxEntries   = 1024
	backupRestoreMaxFileSize  = 512 << 20
	backupRestoreMaxTotalSize = 512 << 20
	backupMarkupFileName      = "wait-backup-markup"
	backupDatabaseFileName    = "wait.db"
	backupFaviconFileName     = "favicon.ico"
	secretKeyFileName         = ".wait-secrets.key"
	initialAdminCredsFileName = "initial-admin-credentials.json"
)

var (
	ErrBackupArchiveMissingMarkup = errors.New("invalid backup file: missing wait-backup-markup")
	ErrBackupArchiveMissingDB     = errors.New("invalid backup file: missing wait.db")
	ErrRestoreRollbackFailed      = errors.New("backup restore rollback failed")
	validBackupThemeShortPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// isAllowedBackupEntryPath enforces a strict allowlist for files extracted into ./data/
// during backup restore (review-2026-11-30 P1-3). Only wait.db, wait-backup-markup,
// favicon.ico, and theme/<validShort>/... are permitted; host-impacting files such as
// cloudflared binaries, .wait-secrets.key, initial-admin-credentials.json, and backup.zip
// are unconditionally rejected.
func isAllowedBackupEntryPath(rawName string, isDir bool) (string, bool) {
	if strings.ContainsRune(rawName, '\x00') || strings.ContainsRune(rawName, '\\') {
		return "", false
	}
	trimmed := strings.TrimSpace(rawName)
	if trimmed == "" {
		return "", false
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") {
		return "", false
	}
	switch clean {
	case backupDatabaseFileName, backupMarkupFileName, backupFaviconFileName:
		if isDir {
			return "", false
		}
		return clean, true
	case "theme":
		if !isDir {
			return "", false
		}
		return clean, true
	default:
		if !strings.HasPrefix(clean, "theme/") {
			return "", false
		}
		rest := strings.TrimPrefix(clean, "theme/")
		parts := strings.Split(rest, "/")
		if len(parts) == 0 {
			return "", false
		}
		short := parts[0]
		if short == "" || short == "." || short == ".." || !validBackupThemeShortPattern.MatchString(short) {
			return "", false
		}
		if len(parts) == 1 && !isDir {
			return "", false
		}
		return clean, true
	}
}

func validateBackupArchiveEntries(files []*zip.File) error {
	hasMarkup := false
	hasDB := false

	for _, f := range files {
		cleanName := filepath.ToSlash(filepath.Clean(strings.TrimSpace(f.Name)))
		switch cleanName {
		case backupMarkupFileName:
			hasMarkup = true
		case backupDatabaseFileName:
			hasDB = true
		}
		if hasMarkup && hasDB {
			return nil
		}
	}

	if !hasMarkup {
		return ErrBackupArchiveMissingMarkup
	}
	if !hasDB {
		return ErrBackupArchiveMissingDB
	}
	return nil
}

func ValidateBackupArchive(zipPath string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if err := validateBackupArchiveEntries(zr.File); err != nil {
		return err
	}
	// review-2026-09-20 R08: reject archive budget/path errors before restart.
	if len(zr.File) > backupRestoreMaxEntries {
		return errors.New("backup contains too many entries")
	}
	var total uint64
	seen := make(map[string]bool)
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("invalid backup path %q", f.Name)
		}
		// review-2026-11-30 P1-3: enforce strict relative-path allowlist inside ./data/.
		name, allowed := isAllowedBackupEntryPath(f.Name, f.FileInfo().IsDir())
		if !allowed || seen[name] {
			return fmt.Errorf("invalid backup path %q", f.Name)
		}
		seen[name] = true
		if f.UncompressedSize64 > backupRestoreMaxFileSize || f.UncompressedSize64 > uint64(backupRestoreMaxTotalSize)-total {
			return errors.New("backup exceeds 512 MiB decompressed size limit")
		}
		total += f.UncompressedSize64
	}
	return nil
}

// PreflightBackupArchive checks actual decompression, CRC and SQLite integrity
// before the upload is accepted. All work happens in an isolated temp directory.
func PreflightBackupArchive(path string) error {
	if err := ValidateBackupArchive(path); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "wait-restore-preflight-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := unzipToDir(path, dir); err != nil {
		return err
	}
	return validateBackupSQLite(filepath.Join(dir, backupDatabaseFileName))
}

// ValidateBackupDirectory keeps exported backups inside the restore contract.
func ValidateBackupDirectory(dir string) error {
	var total int64
	count := 1 // markup entry
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		count++
		if count > backupRestoreMaxEntries {
			return errors.New("backup contains too many entries")
		}
		if !info.IsDir() {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported backup file %s", path)
			}
			total += info.Size()
			if info.Size() > backupRestoreMaxFileSize || total > backupRestoreMaxTotalSize-1024 {
				return errors.New("backup exceeds 512 MiB restore capacity; reduce retained history before exporting")
			}
		}
		return nil
	})
}

func validateBackupSQLite(dbPath string) error {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	dsnURL := &url.URL{Scheme: "file", Path: absPath}
	query := dsnURL.Query()
	query.Set("mode", "ro")
	query.Set("immutable", "1")
	dsnURL.RawQuery = query.Encode()

	db, err := sql.Open("sqlite3", dsnURL.String())
	if err != nil {
		return fmt.Errorf("open restored sqlite database: %w", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("open restored sqlite database: %w", err)
	}

	rows, err := db.Query("PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("run sqlite quick_check: %w", err)
	}
	quickCheckOK := false
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			rows.Close()
			return fmt.Errorf("read sqlite quick_check: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(result), "ok") {
			quickCheckOK = true
			continue
		}
		rows.Close()
		return fmt.Errorf("sqlite quick_check failed: %s", result)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sqlite quick_check: %w", err)
	}
	if !quickCheckOK {
		return errors.New("sqlite quick_check returned no successful result")
	}

	var coreTables int
	if err := db.QueryRow(`
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name IN ('users', 'configs')
	`).Scan(&coreTables); err != nil {
		return fmt.Errorf("validate restored schema: %w", err)
	}
	var clientTables int
	if err := db.QueryRow(`
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name IN ('clients', 'client_infos')
	`).Scan(&clientTables); err != nil {
		return fmt.Errorf("validate restored client schema: %w", err)
	}
	if coreTables != 2 || clientTables < 1 {
		return fmt.Errorf("restored database is missing expected wait schema")
	}
	return nil
}

type pendingBackupRestore struct {
	dataDir string
	oldDir  string
}

func stageBackupRestore(backupZipPath, dataDir, backupDir string) (*pendingBackupRestore, error) {
	if err := ValidateBackupArchive(backupZipPath); err != nil {
		return nil, err
	}
	restoreTmpDir := dataDir + ".restore.tmp"
	oldDir := dataDir + ".old.tmp"
	if _, err := os.Stat(oldDir); err == nil {
		return nil, fmt.Errorf("preserved rollback directory already exists: %s", oldDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect rollback directory: %w", err)
	}
	if err := os.RemoveAll(restoreTmpDir); err != nil {
		return nil, fmt.Errorf("clean restore staging directory: %w", err)
	}
	if err := unzipToDir(backupZipPath, restoreTmpDir); err != nil {
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("extract backup: %w", err)
	}
	if err := validateBackupSQLite(filepath.Join(restoreTmpDir, backupDatabaseFileName)); err != nil {
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("validate backup database: %w", err)
	}
	// review-2026-11-30 P1-3: backups exclude .wait-secrets.key, so carry the live
	// encryption key forward into the staged directory before swapping ./data.
	if err := preserveExistingSecretKey(dataDir, restoreTmpDir); err != nil {
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("preserve secret key: %w", err)
	}

	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("create safety backup directory: %w", err)
	}
	safetyBackupPath := filepath.Join(backupDir, fmt.Sprintf("%s.zip", time.Now().Format("20060102-150405.000000000")))
	if err := zipDirectoryExcluding(dataDir, safetyBackupPath, map[string]struct{}{backupZipPath: {}}); err != nil {
		_ = os.Remove(safetyBackupPath)
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("create safety backup: %w", err)
	}

	if err := os.Rename(dataDir, oldDir); err != nil {
		_ = os.RemoveAll(restoreTmpDir)
		return nil, fmt.Errorf("preserve current data directory: %w", err)
	}
	if err := os.Rename(restoreTmpDir, dataDir); err != nil {
		if rollbackErr := os.Rename(oldDir, dataDir); rollbackErr != nil {
			return nil, errors.Join(ErrRestoreRollbackFailed, err, rollbackErr)
		}
		return nil, fmt.Errorf("activate restored data directory: %w", err)
	}
	log.Printf("[restore] staged validated backup; current data remains at %s until initialization succeeds", oldDir)
	log.Printf("[restore] pre-restore safety backup retained at %s", safetyBackupPath)
	return &pendingBackupRestore{dataDir: dataDir, oldDir: oldDir}, nil
}

func preserveExistingSecretKey(dataDir, restoreTmpDir string) error {
	srcPath := filepath.Join(dataDir, secretKeyFileName)
	info, err := os.Lstat(srcPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	keyBytes, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	dstPath := filepath.Join(restoreTmpDir, secretKeyFileName)
	return os.WriteFile(dstPath, keyBytes, 0o600)
}

func (p *pendingBackupRestore) commit() {
	_ = os.Remove(filepath.Join(p.dataDir, backupMarkupFileName))
	if err := os.RemoveAll(p.oldDir); err != nil {
		log.Printf("[restore] restored database initialized, but preserved old data could not be removed: %v", err)
		return
	}
	log.Printf("[restore] restored database initialized successfully")
}

func (p *pendingBackupRestore) rollback() error {
	if err := os.RemoveAll(p.dataDir); err != nil {
		return fmt.Errorf("%w: remove failed restored directory: %v", ErrRestoreRollbackFailed, err)
	}
	if err := os.Rename(p.oldDir, p.dataDir); err != nil {
		return fmt.Errorf("%w: restore original data directory: %v", ErrRestoreRollbackFailed, err)
	}
	return nil
}

func normalizeTaskResultRows(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&models.TaskResult{}) {
		return nil
	}
	if db.Dialector.Name() != "sqlite" {
		return nil
	}

	var duplicatePairs int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM (
			SELECT 1
			FROM task_results
			GROUP BY task_id, client
			HAVING COUNT(*) > 1
		) dup_pairs
	`).Scan(&duplicatePairs).Error; err != nil {
		return err
	}
	if duplicatePairs == 0 {
		return nil
	}

	log.Printf("Normalizing %d duplicate task_results pair(s) before unique index migration", duplicatePairs)
	return db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`
			DELETE FROM task_results
			WHERE rowid NOT IN (
				SELECT rowid FROM (
					SELECT
						rowid,
						ROW_NUMBER() OVER (
							PARTITION BY task_id, client
							ORDER BY
								CASE WHEN finished_at IS NOT NULL THEN 1 ELSE 0 END DESC,
								CASE WHEN COALESCE(result, '') <> '' THEN 1 ELSE 0 END DESC,
								CASE WHEN exit_code IS NOT NULL THEN 1 ELSE 0 END DESC,
								COALESCE(finished_at, created_at) DESC,
								created_at DESC,
								rowid DESC
						) AS rn
					FROM task_results
				) ranked
				WHERE rn = 1
			)
		`).Error
	})
}

// zipDirectoryExcluding 将 srcDir 打包为 dstZip，exclude 是绝对路径集合需要排除。
// review-2026-12-10: skip symlinks and non-regular files, always exclude secret
// key and initial admin credentials, and create the zip with 0o600 permissions.
func zipDirectoryExcluding(srcDir, dstZip string, exclude map[string]struct{}) error {
	// 规范化排除路径为绝对路径
	normExclude := make(map[string]struct{}, len(exclude))
	for p := range exclude {
		abs, _ := filepath.Abs(p)
		normExclude[abs] = struct{}{}
	}

	out, err := os.OpenFile(dstZip, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
		}
	}()

	zw := zip.NewWriter(out)
	zwClosed := false
	defer func() {
		if !zwClosed {
			_ = zw.Close()
		}
	}()

	absSrc, _ := filepath.Abs(srcDir)
	walkErr := filepath.Walk(absSrc, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// Skip symlinks unconditionally to prevent reading arbitrary files outside srcDir.
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		// 排除 backup.zip 本身及显式排除路径
		if _, ok := normExclude[p]; ok {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// 计算 zip 内相对路径
		rel, err := filepath.Rel(absSrc, p)
		if err != nil {
			return err
		}
		// 根目录跳过
		if rel == "." {
			return nil
		}
		// Always exclude sensitive host-local credential material from safety/data zips.
		base := filepath.Base(p)
		if base == secretKeyFileName || base == initialAdminCredsFileName {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// 替换为正斜杠
		zipName := filepath.ToSlash(rel)

		if info.IsDir() {
			_, err := zw.Create(zipName + "/")
			return err
		}
		// Skip non-regular files (FIFOs, sockets, device nodes).
		if !info.Mode().IsRegular() {
			return nil
		}
		// 普通文件
		fh, err := os.Open(p)
		if err != nil {
			return err
		}
		w, err := zw.Create(zipName)
		if err != nil {
			_ = fh.Close()
			return err
		}
		if _, err := io.Copy(w, fh); err != nil {
			_ = fh.Close()
			return err
		}
		return fh.Close()
	})
	if walkErr != nil {
		return walkErr
	}
	zwClosed = true
	if err := zw.Close(); err != nil {
		return err
	}
	closed = true
	return out.Close()
}

// unzipToDir 将 zipPath 解压到 dstDir，包含路径遍历保护
func unzipToDir(zipPath, dstDir string) error {
	return unzipToDirWithLimits(zipPath, dstDir, backupRestoreMaxEntries, backupRestoreMaxFileSize, backupRestoreMaxTotalSize)
}

func unzipToDirWithLimits(zipPath, dstDir string, maxEntries int, maxFileSize, maxTotalSize int64) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	absDst, _ := filepath.Abs(dstDir)
	entryCount := 0
	var totalExtracted int64
	seen := make(map[string]bool)

	for _, f := range zr.File {
		entryCount++
		if entryCount > maxEntries {
			return fmt.Errorf("zip contains too many entries: %d > %d", entryCount, maxEntries)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("illegal symlink in zip: %s", f.Name)
		}
		// review-2026-11-30 P1-3: enforce the same strict ./data/ allowlist at extraction time.
		cleanSlash, allowed := isAllowedBackupEntryPath(f.Name, f.FileInfo().IsDir())
		if !allowed || seen[cleanSlash] {
			return fmt.Errorf("illegal file path in zip: %s", f.Name)
		}
		seen[cleanSlash] = true
		// 构造目标路径并做路径遍历保护
		cleanName := filepath.FromSlash(cleanSlash)
		targetPath := filepath.Join(absDst, cleanName)
		if !strings.HasPrefix(targetPath, absDst+string(os.PathSeparator)) && targetPath != absDst {
			return fmt.Errorf("illegal file path in zip: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o700); err != nil {
				return err
			}
			continue
		}
		if maxFileSize > 0 && f.UncompressedSize64 > uint64(maxFileSize) {
			return fmt.Errorf("zip entry %q exceeds max size", f.Name)
		}
		if maxTotalSize > 0 && totalExtracted >= maxTotalSize {
			return fmt.Errorf("zip exceeds total decompressed size limit")
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			rc.Close()
			return err
		}
		entryLimit := maxFileSize
		if maxTotalSize > 0 {
			remainingTotal := maxTotalSize - totalExtracted
			if remainingTotal <= 0 {
				out.Close()
				rc.Close()
				os.Remove(targetPath)
				return fmt.Errorf("zip exceeds total decompressed size limit")
			}
			if entryLimit <= 0 || remainingTotal < entryLimit {
				entryLimit = remainingTotal
			}
		}

		written, err := io.Copy(out, io.LimitReader(rc, entryLimit+1))
		if err != nil {
			out.Close()
			rc.Close()
			os.Remove(targetPath)
			return err
		}
		out.Close()
		rc.Close()
		if written > entryLimit {
			os.Remove(targetPath)
			if maxTotalSize > 0 && totalExtracted+entryLimit >= maxTotalSize {
				return fmt.Errorf("zip exceeds total decompressed size limit")
			}
			return fmt.Errorf("zip entry %q exceeds max size", f.Name)
		}
		totalExtracted += written
	}
	return nil
}

// mergeClientInfo 将旧版ClientInfo数据迁移到新版Client表
func mergeClientInfo(db *gorm.DB) {
	var clientInfos []common.ClientInfo
	if err := db.Find(&clientInfos).Error; err != nil {
		log.Printf("Failed to read ClientInfo table: %v", err)
		return
	}

	for _, info := range clientInfos {
		var client models.Client
		if err := db.Where("uuid = ?", info.UUID).First(&client).Error; err != nil {
			log.Printf("Could not find Client record with UUID %s: %v", info.UUID, err)
			continue
		}

		// 更新Client记录
		client.Name = info.Name
		client.CpuName = info.CpuName
		client.Virtualization = info.Virtualization
		client.Arch = info.Arch
		client.CpuCores = info.CpuCores
		client.OS = info.OS
		client.GpuName = info.GpuName
		client.IPv4 = info.IPv4
		client.IPv6 = info.IPv6
		client.Region = info.Region
		client.Remark = info.Remark
		client.PublicRemark = info.PublicRemark
		client.MemTotal = info.MemTotal
		client.SwapTotal = info.SwapTotal
		client.DiskTotal = info.DiskTotal
		client.Version = info.Version
		client.Weight = info.Weight
		client.Price = info.Price
		client.BillingCycle = info.BillingCycle
		client.ExpiredAt = models.FromTime(info.ExpiredAt)
		// Save updated Client record
		if err := db.Save(&client).Error; err != nil {
			log.Printf("Failed to update Client record: %v", err)
			continue
		}
	}

	// Backup and rename old table after migration
	if err := db.Migrator().RenameTable("client_infos", "client_infos_backup"); err != nil {
		log.Printf("Failed to backup ClientInfo table: %v", err)
		return
	}
	log.Println("Data migration completed, old table has been backed up as client_infos_backup")
}

func MergeDatabase(db *gorm.DB) {
	if db.Migrator().HasTable("client_infos") {
		log.Println("[>0.0.5] Legacy ClientInfo table detected, starting data migration...")
		mergeClientInfo(db)
	}
	if db.Migrator().HasColumn(&models.Config{}, "allow_cros") {
		log.Println("[>0.0.5a] Renaming column 'allow_cros' to 'allow_cors' in config table...")
		db.Migrator().RenameColumn(&models.Config{}, "allow_cros", "allow_cors")
	}
	if db.Migrator().HasColumn(&models.LoadNotification{}, "client") {
		log.Println("[>0.1.4] Rebuilding LoadNotification table....")
		db.Migrator().DropTable(&models.LoadNotification{})
	}
	if !db.Migrator().HasTable(&models.OidcProvider{}) && db.Migrator().HasTable(&models.Config{}) {
		log.Println("[>1.0.2] Merge OidcProvider table....")
		var config struct {
			OAuthClientID     string `json:"o_auth_client_id" gorm:"type:varchar(255)"`
			OAuthClientSecret string `json:"o_auth_client_secret" gorm:"type:varchar(255)"`
		}
		if err := db.Raw("SELECT * FROM configs LIMIT 1").Scan(&config).Error; err != nil {
			log.Println("Failed to get config for OIDC provider migration:", err)
		}
		db.AutoMigrate(&models.OidcProvider{})
		j, err := json.Marshal(&map[string]string{
			"client_id":     config.OAuthClientID,
			"client_secret": config.OAuthClientSecret,
		})
		if err != nil {
			log.Println("Failed to marshal OIDC provider config:", err)
			return
		}
		db.Save(&models.OidcProvider{
			Name:     "github",
			Addition: string(j),
		})
		db.AutoMigrate(&models.Config{})
		db.Model(&models.Config{}).Where("id = 1").Update("o_auth_provider", "github")
	}
	if !db.Migrator().HasTable(&models.MessageSenderProvider{}) && db.Migrator().HasTable(&models.Config{}) {
		log.Println("[>1.0.2] Migrate MessageSender configuration....")
		var config struct {
			TelegramBotToken   string `json:"telegram_bot_token" gorm:"type:varchar(255)"`
			TelegramChatID     string `json:"telegram_chat_id" gorm:"type:varchar(255)"`
			TelegramEndpoint   string `json:"telegram_endpoint" gorm:"type:varchar(255)"`
			EmailHost          string `json:"email_host" gorm:"type:varchar(255)"`
			EmailPort          int    `json:"email_port" gorm:"type:int"`
			EmailUsername      string `json:"email_username" gorm:"type:varchar(255)"`
			EmailPassword      string `json:"email_password" gorm:"type:varchar(255)"`
			EmailSender        string `json:"email_sender" gorm:"type:varchar(255)"`
			EmailReceiver      string `json:"email_receiver" gorm:"type:varchar(255)"`
			EmailUseSSL        bool   `json:"email_use_ssl" gorm:"type:boolean"`
			NotificationMethod string `json:"notification_method" gorm:"type:varchar(50)"`
		}
		if err := db.Raw("SELECT * FROM configs LIMIT 1").Scan(&config).Error; err != nil {
			log.Println("Failed to get config for MessageSender migration:", err)
		}

		db.AutoMigrate(&models.MessageSenderProvider{})

		// 迁移Telegram配置
		if config.NotificationMethod == "telegram" && config.TelegramBotToken != "" {
			telegramConfig := map[string]interface{}{
				"bot_token": config.TelegramBotToken,
				"chat_id":   config.TelegramChatID,
				"endpoint":  config.TelegramEndpoint,
			}
			if telegramConfig["endpoint"] == "" {
				telegramConfig["endpoint"] = "https://api.telegram.org/bot"
			}
			telegramConfigJSON, err := json.Marshal(telegramConfig)
			if err != nil {
				log.Println("Failed to marshal Telegram config:", err)
			} else {
				db.Save(&models.MessageSenderProvider{
					Name:     "telegram",
					Addition: string(telegramConfigJSON),
				})
			}
		}

		// 迁移Email配置
		if config.NotificationMethod == "email" && config.EmailHost != "" {
			emailConfig := map[string]interface{}{
				"host":     config.EmailHost,
				"port":     config.EmailPort,
				"username": config.EmailUsername,
				"password": config.EmailPassword,
				"sender":   config.EmailSender,
				"receiver": config.EmailReceiver,
				"use_ssl":  config.EmailUseSSL,
			}
			emailConfigJSON, err := json.Marshal(emailConfig)
			if err != nil {
				log.Println("Failed to marshal Email config:", err)
			} else {
				db.Save(&models.MessageSenderProvider{
					Name:     "email",
					Addition: string(emailConfigJSON),
				})
			}
		}

		// 删除旧的配置字段
		if db.Migrator().HasColumn(&models.Config{}, "telegram_bot_token") {
			db.Migrator().DropColumn(&models.Config{}, "telegram_bot_token")
		}
		if db.Migrator().HasColumn(&models.Config{}, "telegram_chat_id") {
			db.Migrator().DropColumn(&models.Config{}, "telegram_chat_id")
		}
		if db.Migrator().HasColumn(&models.Config{}, "telegram_endpoint") {
			db.Migrator().DropColumn(&models.Config{}, "telegram_endpoint")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_host") {
			db.Migrator().DropColumn(&models.Config{}, "email_host")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_port") {
			db.Migrator().DropColumn(&models.Config{}, "email_port")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_username") {
			db.Migrator().DropColumn(&models.Config{}, "email_username")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_password") {
			db.Migrator().DropColumn(&models.Config{}, "email_password")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_sender") {
			db.Migrator().DropColumn(&models.Config{}, "email_sender")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_receiver") {
			db.Migrator().DropColumn(&models.Config{}, "email_receiver")
		}
		if db.Migrator().HasColumn(&models.Config{}, "email_use_ssl") {
			db.Migrator().DropColumn(&models.Config{}, "email_use_ssl")
		}
	}

	if db.Migrator().HasTable(&models.Subscription{}) && !db.Migrator().HasColumn(&models.Subscription{}, "auto_renewal") {
		log.Println("[>2026.04.15] Adding missing auto_renewal column to subscriptions table...")
		if err := db.Migrator().AddColumn(&models.Subscription{}, "AutoRenewal"); err != nil {
			log.Printf("Failed to add auto_renewal column to subscriptions table: %v", err)
		}
	}
}

var (
	dbMu         sync.RWMutex
	instance     *gorm.DB
	readInstance *gorm.DB
	initErr      error
	initialized  bool
)

func isMemorySQLiteDSN(dsn string) bool {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" || trimmed == ":memory:" {
		return true
	}
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "file::memory:") || strings.Contains(lower, "mode=memory")
}

func sqliteFilePathFromDSN(dsn string) string {
	if isMemorySQLiteDSN(dsn) {
		return ""
	}
	trimmed := strings.TrimSpace(dsn)
	if strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		trimmed = trimmed[len("file:"):]
	}
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func ensureSQLiteParentDir(dbFilePath string) error {
	if dbFilePath == "" {
		return nil
	}
	dir := filepath.Dir(dbFilePath)
	if dir == "" || dir == "." || dir == string(filepath.Separator) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create sqlite parent directory %q: %w", dir, err)
	}
	cleanDir := filepath.Clean(dir)
	cleanTmp := filepath.Clean(os.TempDir())
	if cleanDir != cleanTmp && cleanDir != "/tmp" && cleanDir != "/var/tmp" {
		if err := os.Chmod(cleanDir, 0o700); err != nil {
			log.Printf("Failed to restrict permissions on sqlite directory %s: %v", cleanDir, err)
		}
	}
	return nil
}

func secureSQLiteFiles(dbFilePath string) {
	if dbFilePath == "" {
		return
	}
	for _, candidate := range []string{dbFilePath, dbFilePath + "-wal", dbFilePath + "-shm"} {
		if err := os.Chmod(candidate, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("Failed to restrict permissions on sqlite file %s: %v", candidate, err)
		}
	}
}

func openSQLiteReadPool(dbFilePath string, logConfig *gorm.Config) (*gorm.DB, error) {
	if dbFilePath == "" {
		return nil, nil
	}
	if _, err := os.Stat(dbFilePath); err != nil {
		return nil, nil
	}
	absPath, err := filepath.Abs(dbFilePath)
	if err != nil {
		return nil, err
	}
	dsnURL := &url.URL{Scheme: "file", Path: absPath}
	q := dsnURL.Query()
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	q.Set("_query_only", "1")
	q.Set("_cache_size", "-16000")
	dsnURL.RawQuery = q.Encode()

	rdb, err := gorm.Open(sqlite.Open(dsnURL.String()), logConfig)
	if err != nil {
		return nil, err
	}
	sqlDB, err := rdb.DB()
	if err != nil {
		return nil, err
	}
	readConns := min(4, max(2, runtime.NumCPU()))
	sqlDB.SetMaxOpenConns(readConns)
	sqlDB.SetMaxIdleConns(readConns)
	sqlDB.SetConnMaxLifetime(0)
	sqlDB.SetConnMaxIdleTime(0)

	rdb.Exec("PRAGMA query_only = ON;")
	rdb.Exec("PRAGMA cache_size = -16000;")
	rdb.Exec("PRAGMA temp_store = MEMORY;")
	rdb.Exec("PRAGMA mmap_size = 134217728;")
	return rdb, nil
}

func GetDBInstance() *gorm.DB {
	dbMu.RLock()
	if initialized {
		db := instance
		dbMu.RUnlock()
		return db
	}
	dbMu.RUnlock()

	dbMu.Lock()
	defer dbMu.Unlock()
	if initialized {
		return instance
	}
	w, r, err := initializeDatabasePair()
	instance = w
	readInstance = r
	initErr = err
	initialized = true
	return instance
}

// GetReadDB returns the read-only SQLite connection pool for file-backed WAL databases
// so heavy read queries do not block the single writer connection. For in-memory or
// test-overridden databases it falls back transparently to GetDBInstance().
// review-2026-12-10
func GetReadDB() *gorm.DB {
	writer := GetDBInstance()
	dbMu.RLock()
	reader := readInstance
	dbMu.RUnlock()
	if reader != nil {
		return reader
	}
	return writer
}

// CloseDB closes both the read-only pool and writer database connections.
// review-2026-12-10
func CloseDB() error {
	dbMu.Lock()
	r := readInstance
	w := instance
	readInstance = nil
	instance = nil
	dbMu.Unlock()

	var errs []error
	if r != nil && r != w {
		if sqlDB, err := r.DB(); err == nil {
			if cerr := sqlDB.Close(); cerr != nil {
				errs = append(errs, cerr)
			}
		}
	}
	if w != nil {
		if sqlDB, err := w.DB(); err == nil {
			if cerr := sqlDB.Close(); cerr != nil {
				errs = append(errs, cerr)
			}
		}
	}
	return errors.Join(errs...)
}

// ResetDBForTest closes any open writer/read pools and resets singleton state so
// the next GetDBInstance/GetReadDB call re-initializes from flags. Tests only.
// review-2026-12-10
func ResetDBForTest() {
	_ = CloseDB()
	dbMu.Lock()
	initialized = false
	initErr = nil
	dbMu.Unlock()
}

// OverrideDBForTest 把单例临时替换为测试数据库（典型用法：内存 SQLite），
// 返回还原函数供 defer 调用。仅供测试使用，生产代码不得调用。
// review-2026-10-05 / review-2026-12-10
func OverrideDBForTest(db *gorm.DB) (restore func()) {
	dbMu.Lock()
	old := instance
	oldRead := readInstance
	oldInitialized := initialized
	oldInitErr := initErr
	instance = db
	readInstance = nil
	initialized = true
	initErr = nil
	dbMu.Unlock()
	return func() {
		dbMu.Lock()
		instance = old
		readInstance = oldRead
		initialized = oldInitialized
		initErr = oldInitErr
		dbMu.Unlock()
	}
}

// RunOptimize executes SQLite PRAGMA optimize on the writer database to refresh
// query planner statistics without full ANALYZE overhead. review-2026-12-10
func RunOptimize() {
	db := GetDBInstance()
	if db == nil {
		return
	}
	if err := db.Exec("PRAGMA optimize;").Error; err != nil {
		log.Printf("PRAGMA optimize failed: %v", err)
	}
}

// RunIncrementalVacuum 触发一次 SQLite incremental_vacuum，回收 DELETE 留下的空闲页。
// 仅对 auto_vacuum=INCREMENTAL 的库生效；对老库（NONE）是 no-op，无副作用。
// 每次最多回收 1000 页（约 4MB），避免一次性 vacuum 长时间阻塞写。
// 放在定时清理任务后调用（review-P1 #11）。
func RunIncrementalVacuum() {
	db := GetDBInstance()
	if db == nil {
		return
	}
	if err := db.Exec("PRAGMA incremental_vacuum(1000);").Error; err != nil {
		log.Printf("incremental_vacuum failed: %v", err)
	}
}

func GetDB() (*gorm.DB, error) {
	db := GetDBInstance()
	dbMu.RLock()
	err := initErr
	dbMu.RUnlock()
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	return db, nil
}

func initializeDatabase() (*gorm.DB, error) {
	w, r, err := initializeDatabasePair()
	if err != nil {
		return nil, err
	}
	dbMu.Lock()
	oldRead := readInstance
	readInstance = r
	dbMu.Unlock()
	if oldRead != nil && oldRead != r {
		if sqlDB, dbErr := oldRead.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
	}
	return w, nil
}

func initializeDatabasePair() (database *gorm.DB, readDB *gorm.DB, returnErr error) {
	var err error
	var openedDB *gorm.DB
	var openedReadDB *gorm.DB

	var pendingRestore *pendingBackupRestore
	backupZipPath := filepath.Join(".", "data", "backup.zip")
	if _, statErr := os.Stat(backupZipPath); statErr == nil {
		restoredDBPath, pathErr := filepath.Abs(filepath.Join(".", "data", backupDatabaseFileName))
		configuredDBPath, configuredPathErr := filepath.Abs(flags.DatabaseFile)
		if pathErr != nil || configuredPathErr != nil || flags.DatabaseFile == "" || configuredDBPath != restoredDBPath {
			return nil, nil, fmt.Errorf("backup restore requires --database %s; configured path is %q", restoredDBPath, flags.DatabaseFile)
		}
		pendingRestore, err = stageBackupRestore(backupZipPath, "./data", "./backup")
		if err != nil {
			if errors.Is(err, ErrRestoreRollbackFailed) {
				return nil, nil, err
			}
			log.Printf("[restore] backup restore aborted; continuing with current data: %v", err)
			pendingRestore = nil
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("inspect backup archive: %w", statErr)
	}
	defer func() {
		if returnErr != nil {
			if openedReadDB != nil {
				if sqlDB, dbErr := openedReadDB.DB(); dbErr == nil {
					_ = sqlDB.Close()
				}
			}
		}
		if pendingRestore == nil {
			return
		}
		if returnErr == nil {
			pendingRestore.commit()
			return
		}
		if openedDB != nil {
			if sqlDB, dbErr := openedDB.DB(); dbErr == nil {
				_ = sqlDB.Close()
			}
		}
		if rollbackErr := pendingRestore.rollback(); rollbackErr != nil {
			returnErr = errors.Join(returnErr, rollbackErr)
		}
	}()

	logConfig := &gorm.Config{
		Logger: logutil.NewGormLogger(),
	}

	var db *gorm.DB
	dbFilePath := sqliteFilePathFromDSN(flags.DatabaseFile)

	// 根据数据库类型选择不同的连接方式
	switch flags.DatabaseType {
	case "sqlite", "":
		// review-2026-12-10: ensure parent dir is 0o700 for file-backed SQLite DBs.
		if err := ensureSQLiteParentDir(dbFilePath); err != nil {
			return nil, nil, err
		}
		// SQLite 连接
		// WAL 模式下的性能与可靠性优化（audit-P3 / review-2026-12-10）：
		// - synchronous=NORMAL：WAL 模式下 NORMAL 足够安全，减少每次 commit 的 fsync。
		// - busy_timeout=5000：遇锁时等待最多 5 秒而非立即报错，缓解瞬时锁竞争。
		// - _txlock=immediate（文件库）：提前拿写锁，避免 DEFERRED 事务升级时触发 SQLITE_BUSY 死锁。
		// - _cache_size=-16000：16 MiB 页缓存；SetConnMaxLifetime(0) 避免 5 分钟回收导致缓存失效。
		dsn := flags.DatabaseFile
		if dsn != "" {
			sep := "?"
			if strings.Contains(dsn, "?") {
				sep = "&"
			}
			params := "_synchronous=NORMAL&_busy_timeout=5000&_cache_size=-16000"
			if dbFilePath != "" {
				params += "&_txlock=immediate"
			}
			dsn += sep + params
		}
		db, err = gorm.Open(sqlite.Open(dsn), logConfig)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to connect to SQLite3 database: %w", err)
		}
		openedDB = db
		log.Printf("Using SQLite database file: %s", flags.DatabaseFile)
		// auto_vacuum=INCREMENTAL：删数据后能通过 incremental_vacuum 回收磁盘空间（review-P1 #11）。
		db.Exec("PRAGMA auto_vacuum = INCREMENTAL;")
		if err := db.Exec("PRAGMA journal_mode = WAL;").Error; err != nil {
			log.Printf("Failed to enable WAL mode for SQLite: %v", err)
		}
		if err := db.Exec("PRAGMA wal_autocheckpoint = 1000;").Error; err != nil {
			log.Printf("Failed to set wal_autocheckpoint for SQLite: %v", err)
		}
		// review-2026-12-10: tune page cache, temp store, and mmap on persistent writer conn.
		db.Exec("PRAGMA cache_size = -16000;")
		db.Exec("PRAGMA temp_store = MEMORY;")
		db.Exec("PRAGMA mmap_size = 134217728;")

		sqlDB, dbErr := db.DB()
		if dbErr != nil {
			return nil, nil, fmt.Errorf("failed to access SQLite connection pool: %w", dbErr)
		}
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(0)
		sqlDB.SetConnMaxIdleTime(0)
		db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
		db.Exec("PRAGMA incremental_vacuum(1000);")
		secureSQLiteFiles(dbFilePath)
	default:
		// MySQL/其它数据库后端曾经在此分支，但对应实现从未完成（gorm.io/driver/mysql 从未加入 go.mod）。
		// 保留显式报错，避免用户被 --db-type/WAIT_DB_TYPE 误导后才发现不可用。仅 sqlite 受支持。
		return nil, nil, fmt.Errorf("unsupported database type %q: only sqlite is supported", flags.DatabaseType)
	}
	if err := config.SetDb(db); err != nil {
		return nil, nil, err
	}
	MergeDatabase(db)
	// 自动迁移模型
	err = db.AutoMigrate(
		&models.User{},
		&models.Client{},
		&models.Record{},
		&models.GPURecord{},
		// &models.Config{},
		&models.Log{},
		&models.Clipboard{},
		&models.LoadNotification{},
		&models.OfflineNotification{},
		&models.PingRecord{},
		&models.PingTask{},
		&models.TrafficState{},
		&models.OidcProvider{},
		&models.MessageSenderProvider{},
		&models.ThemeConfiguration{},
		&models.Incident{},
		&models.IncidentEvent{},
		&models.OpenAIRelay{},
		&models.SyntheticCheck{},
		&models.SyntheticResult{},
		&models.MaintenanceWindow{},
		&models.NotificationRoute{},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create tables: %w", err)
	}
	err = db.Table("records_long_term").AutoMigrate(
		&models.Record{},
	)
	if err != nil {
		log.Printf("Failed to create records_long_term table, it may already exist: %v", err)
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_records_client_time ON records (client, time)")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_records_lt_client_time ON records_long_term (client, time)")

	err = db.Table("gpu_records_long_term").AutoMigrate(
		&models.GPURecord{},
	)
	if err != nil {
		log.Printf("Failed to create gpu_records_long_term table, it may already exist: %v", err)
	}
	// device_id is optional for legacy agents. Including the legacy index/name
	// columns preserves their old identity while new agents remain stable across
	// array reordering. review-2026-08-16 P2-14
	db.Exec("DROP INDEX IF EXISTS idx_gpu_records_lt_client_device_time")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_gpu_records_lt_client_identity_time ON gpu_records_long_term (client, device_id, device_index, device_name, time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_ping_records_client_time ON ping_records (client, time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_ping_records_task_time ON ping_records (task_id, time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_ping_records_client_task_time ON ping_records (client, task_id, time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_synthetic_results_check_time ON synthetic_results (check_id, checked_at)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_synthetic_results_check_status_time ON synthetic_results (check_id, status, checked_at)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_synthetic_results_check_success_time ON synthetic_results (check_id, success, checked_at)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_incidents_status_last_seen ON incidents (status, last_seen_at)")
	// review-2026-09-23 phase2-rule-routes: notification_routes 从 source 单列唯一
	// 改为 (source, rule_id) 复合唯一，支持具体 load/synthetic 规则覆盖来源链。
	// AutoMigrate 不会 drop 旧索引，旧的单列唯一会让规则覆盖插入失败，必须显式清理。
	db.Exec("DROP INDEX IF EXISTS idx_notification_routes_source")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_notification_routes_source_rule ON notification_routes (source, rule_id)")
	// review-2026-08-12 incident-cycle: fingerprints identify a fault source, but
	// are unique only while the fault is active. A recovered source may create a
	// new incident cycle without overwriting its history.
	db.Exec("DROP INDEX IF EXISTS idx_incidents_fingerprint")
	db.Exec("DROP INDEX IF EXISTS idx_incidents_fingerprint_unique")
	db.Exec("UPDATE incidents SET status = 'open' WHERE status = 'acknowledged'")
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_incidents_active_fingerprint ON incidents (fingerprint) WHERE status = 'open'")
	db.Exec("DROP INDEX IF EXISTS idx_gpu_records_client_device_time")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_gpu_records_client_identity_time ON gpu_records (client, device_id, device_index, device_name, time)")
	// 清理历史 GORM 自动创建的单列索引（P-M3 移除了对应标签，但 AutoMigrate 不会
	// drop 已有索引）：client/device_index 单列查询均被上面的复合索引覆盖，删掉省写 I/O。
	db.Exec("DROP INDEX IF EXISTS idx_gpu_records_client")
	db.Exec("DROP INDEX IF EXISTS idx_gpu_records_device_index")
	// review-2026-12-10: drop legacy redundant single-column indexes and duplicate
	// non-unique composite index on records_long_term.
	db.Exec("DROP INDEX IF EXISTS idx_records_client")
	db.Exec("DROP INDEX IF EXISTS idx_records_long_term_client")
	db.Exec("DROP INDEX IF EXISTS idx_records_long_term_client_time")
	db.Exec("DROP INDEX IF EXISTS idx_ping_records_client")
	db.Exec("DROP INDEX IF EXISTS idx_ping_records_task_id")
	db.Exec("DROP INDEX IF EXISTS idx_synthetic_results_check_id")
	db.Exec("DROP INDEX IF EXISTS idx_synthetic_results_success")
	db.Exec("DROP INDEX IF EXISTS idx_synthetic_results_status")
	err = db.AutoMigrate(
		&models.Session{},
	)
	if err != nil {
		log.Printf("Failed to create Session table, it may already exist: %v", err)
	}
	if err := normalizeTaskResultRows(db); err != nil {
		log.Printf("Failed to normalize TaskResult rows before migration: %v", err)
	}
	err = db.AutoMigrate(
		&models.Task{},
		&models.TaskResult{},
	)
	if err != nil {
		log.Printf("Failed to create Task and TaskResult table, it may already exist: %v", err)
	}

	err = db.AutoMigrate(
		&models.Subscription{},
	)
	if err != nil {
		log.Printf("Failed to create Subscription table, it may already exist: %v", err)
	}

	// Ensure -wal/-shm created during migrations also have 0o600 permissions.
	secureSQLiteFiles(dbFilePath)

	// review-2026-12-10: open dedicated read-only pool for file-backed WAL databases.
	if dbFilePath != "" {
		rdb, readErr := openSQLiteReadPool(dbFilePath, logConfig)
		if readErr != nil {
			log.Printf("Failed to open SQLite read-only pool, falling back to writer DB: %v", readErr)
		} else {
			openedReadDB = rdb
			readDB = rdb
		}
	}

	database = db
	return database, readDB, nil
}
