package cmd

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
)

// Shared credential helpers — used by both server startup and credential tests.
const (
	InitialAdminCredentialsPath = "./data/initial-admin-credentials.json"
)

type InitialAdminCredentials struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	GeneratedAt string `json:"generated_at"`
}

func writeInitialAdminCredentials(username, password string) (string, error) {
	if err := os.MkdirAll("./data", 0o700); err != nil {
		return "", err
	}
	payload, err := json.MarshalIndent(InitialAdminCredentials{
		Username:    username,
		Password:    password,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(InitialAdminCredentialsPath, payload, 0o600); err != nil {
		return "", err
	}
	return InitialAdminCredentialsPath, nil
}

func cleanupInitialAdminCredentials() (bool, error) {
	if err := os.Remove(InitialAdminCredentialsPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func removeInitialAdminCredentialsAfterFirstSuccessLogin() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		shouldCleanup := false
		switch {
		case c.Request.Method == http.MethodPost && c.Request.URL.Path == "/api/login" && c.Writer.Status() == http.StatusOK:
			shouldCleanup = true
		case c.Request.Method == http.MethodPost && c.Request.URL.Path == "/api/oauth/2fa" && c.Writer.Status() == http.StatusOK:
			// review-2026-11-30 P2-7: remove bootstrap credentials after OAuth+2FA login too.
			shouldCleanup = true
		case c.Request.Method == http.MethodPost && c.Request.URL.Path == "/api/admin/update/user" && c.Writer.Status() == http.StatusOK:
			// review-2026-11-30 P2-7: remove bootstrap credentials after admin credential update.
			shouldCleanup = true
		}
		if !shouldCleanup {
			return
		}
		removed, err := cleanupInitialAdminCredentials()
		if err != nil {
			log.Printf("Failed to remove initial admin credentials file after successful login: %v", err)
			return
		}
		if removed {
			log.Printf("Removed initial admin credentials file after first successful login")
		}
	}
}
