package cmd

import (
	"log/slog"

	"github.com/spf13/cobra"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/systemupdate"
)

// applyUpgradeCmd is invoked by the root ExecStartPre hook:
//
//	ExecStartPre=+/usr/local/bin/wait-monitor apply-upgrade
//
// It must always exit 0: on validation/apply failure the old binary stays in
// place (or is restored) and the main service should still start normally.
var applyUpgradeCmd = &cobra.Command{
	Use:    "apply-upgrade",
	Short:  "Apply a staged self-update before starting the server",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		outcome, err := systemupdate.ApplyStagedUpgrade()
		if err != nil {
			logutil.Error("SYSTEM_UPDATE", "apply-upgrade finished with error (service will continue with current binary)",
				slog.String("outcome", string(outcome)),
				slog.String("error", err.Error()),
			)
			return
		}
		logutil.Info("SYSTEM_UPDATE", "apply-upgrade finished",
			slog.String("outcome", string(outcome)))
	},
}

func init() {
	RootCmd.AddCommand(applyUpgradeCmd)
}
