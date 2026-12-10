package cmd

import (
	"fmt"
	"log"
	"log/slog"

	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	logutil "github.com/wait/wait/utils/log"
)

// InitDatabase ensures the database is initialized and a default admin account
// exists. It also detects legacy password hashes and logs a notice.
func InitDatabase() error {
	var count int64 = 0
	db, err := dbcore.GetDB()
	if err != nil {
		return fmt.Errorf("failed to initialize database: %w", err)
	}
	if err := db.Model(&models.User{}).Count(&count).Error; err != nil {
		return fmt.Errorf("failed to count existing users: %w", err)
	}
	// review-2026-12-10: migrate legacy plaintext 2FA secrets and client tokens at startup.
	if err := accounts.MigrateLegacy2FASecrets(); err != nil {
		return fmt.Errorf("failed to migrate legacy 2FA secrets: %w", err)
	}
	if err := clients.MigrateLegacyClientTokens(); err != nil {
		return fmt.Errorf("failed to migrate legacy client tokens: %w", err)
	}
	if count == 0 {
		user, passwd, err := accounts.CreateDefaultAdminAccount()
		if err != nil {
			return fmt.Errorf("failed to create default admin account: %w", err)
		}
		credentialPath, credErr := writeInitialAdminCredentials(user, passwd)
		if credErr != nil {
			log.Printf("Default admin account created for %s, but failed to persist initial credentials: %v", user, credErr)
			return nil
		}
		log.Printf("Default admin account created for %s. Initial credentials written to %s", user, credentialPath)
	} else {
		if removed, err := cleanupInitialAdminCredentials(); err == nil && removed {
			log.Printf("Removed stale initial admin credentials file")
		}
	}
	legacyCount, err := accounts.LegacyPasswordUserCount()
	if err != nil {
		logutil.Warn("SECURITY", "failed to scan legacy password users",
			slog.String("error", err.Error()),
		)
		return nil
	}
	if legacyCount > 0 {
		// 升级日志渠道（review M1）：与既有 [DANGER] / 安全告警风格统一，
		// 并落审计事件，便于运维侧检索与告警。
		msg := fmt.Sprintf("Detected %d account(s) still using legacy SHA-256 password hash; hashes will be upgraded on successful login", legacyCount)
		logutil.Warn("SECURITY", msg)
		auditlog.EventLog("warn", msg)
	}
	return nil
}
