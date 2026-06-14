package cmd

import (
	"fmt"
	"log"

	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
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
		log.Printf("Failed to scan legacy password users: %v", err)
		return nil
	}
	if legacyCount > 0 {
		log.Printf("Detected %d account(s) still using legacy password hash; hashes will be upgraded on successful login", legacyCount)
	}
	return nil
}
