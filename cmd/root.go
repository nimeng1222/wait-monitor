package cmd

import (
	"fmt"
	"os"

	"github.com/wait/wait/cmd/flags"

	"github.com/spf13/cobra"
)

func GetEnv(key, defaultValue string) string {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	return value
}

// 从环境变量获取默认值
var (
	dbTypeEnv = GetEnv("WAIT_DB_TYPE", "sqlite")
	dbFileEnv = GetEnv("WAIT_DB_FILE", "./data/wait.db")
	dbHostEnv = GetEnv("WAIT_DB_HOST", "localhost")
	dbPortEnv = GetEnv("WAIT_DB_PORT", "3306")
	dbUserEnv = GetEnv("WAIT_DB_USER", "root")
	dbPassEnv = GetEnv("WAIT_DB_PASS", "")
	dbNameEnv = GetEnv("WAIT_DB_NAME", "wait")
)

var RootCmd = &cobra.Command{
	Use:   "wait",
	Short: "wait is a simple server monitoring tool",
	Long: `wait is a simple server monitoring tool. 
Made by Akizon77 with love.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SetArgs([]string{"server"})
		return cmd.Execute()
	},
}

func Execute() error {
	if err := RootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return err
	}
	return nil
}

func init() {
	// 设置命令行参数，提供环境变量作为默认值
	RootCmd.PersistentFlags().StringVarP(&flags.DatabaseType, "db-type", "t", dbTypeEnv, "Database type (sqlite, mysql) [env: WAIT_DB_TYPE]")
	RootCmd.PersistentFlags().StringVarP(&flags.DatabaseFile, "database", "d", dbFileEnv, "SQLite database file path [env: WAIT_DB_FILE]")
	RootCmd.PersistentFlags().StringVar(&flags.DatabaseHost, "db-host", dbHostEnv, "MySQL/Other database host address [env: WAIT_DB_HOST]")
	RootCmd.PersistentFlags().StringVar(&flags.DatabasePort, "db-port", dbPortEnv, "MySQL/Other database port [env: WAIT_DB_PORT]")
	RootCmd.PersistentFlags().StringVar(&flags.DatabaseUser, "db-user", dbUserEnv, "MySQL/Other database username [env: WAIT_DB_USER]")
	RootCmd.PersistentFlags().StringVar(&flags.DatabasePass, "db-pass", dbPassEnv, "MySQL/Other database password [env: WAIT_DB_PASS]")
	RootCmd.PersistentFlags().StringVar(&flags.DatabaseName, "db-name", dbNameEnv, "MySQL/Other database name [env: WAIT_DB_NAME]")
}
