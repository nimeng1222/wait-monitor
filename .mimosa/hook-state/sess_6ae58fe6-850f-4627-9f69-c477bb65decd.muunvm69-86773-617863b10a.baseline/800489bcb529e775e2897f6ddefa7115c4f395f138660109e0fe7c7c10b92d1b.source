package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

var (
	ChpasswdUsername      string
	ChpasswdPasswordStdin bool
)

func readPasswordLine(input io.Reader) (string, error) {
	password, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	password = strings.TrimSuffix(password, "\n")
	password = strings.TrimSuffix(password, "\r")
	if password == "" {
		return "", errors.New("password from stdin is empty")
	}
	return password, nil
}

func runChpasswd(cmd *cobra.Command) error {
	username := strings.TrimSpace(ChpasswdUsername)
	if username == "" {
		return errors.New("--user is required")
	}
	if !ChpasswdPasswordStdin {
		return errors.New("--password-stdin is required; the password is not accepted as a command-line argument")
	}
	if _, err := os.Stat(flags.DatabaseFile); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("database file does not exist: %s", flags.DatabaseFile)
		}
		return fmt.Errorf("inspect database file: %w", err)
	}

	password, err := readPasswordLine(cmd.InOrStdin())
	if err != nil {
		return fmt.Errorf("read password: %w", err)
	}
	db, err := dbcore.GetDB()
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	var user models.User
	if err := db.Where("LOWER(username) = LOWER(?)", username).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("user %q not found", username)
		}
		return fmt.Errorf("load user %q: %w", username, err)
	}
	if err := accounts.ForceResetPassword(user.Username, password); err != nil {
		return fmt.Errorf("change password for %q: %w", user.Username, err)
	}
	if err := accounts.DeleteSessionsByUUID(user.UUID); err != nil {
		return fmt.Errorf("password changed but failed to revoke sessions for %q: %w", user.Username, err)
	}

	cmd.Printf("Password changed successfully for user %s.\n", user.Username)
	return nil
}

var ChpasswdCmd = &cobra.Command{
	Use:   "chpasswd --user <username> --password-stdin",
	Short: "Force change password",
	Long:  "Force change an administrator password and revoke that user's sessions",
	Example: `read -rs WAIT_NEW_PASSWORD
printf '%s\n' "$WAIT_NEW_PASSWORD" | wait chpasswd --user admin --password-stdin`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runChpasswd(cmd)
	},
}

func init() {
	ChpasswdCmd.Flags().StringVarP(&ChpasswdUsername, "user", "u", "", "Username of the account to change")
	ChpasswdCmd.Flags().BoolVar(&ChpasswdPasswordStdin, "password-stdin", false, "Read the new password from stdin")
	RootCmd.AddCommand(ChpasswdCmd)
}
