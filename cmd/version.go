package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/wait/wait/utils"
)

// versionCmd prints the build-time injected version (without the leading "v").
// install-wait.sh uses this stable, offline command to compare the installed
// version before downloading an upgrade.
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print wait-monitor version",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprintln(cmd.OutOrStdout(), utils.CurrentVersion)
	},
}

func init() {
	RootCmd.AddCommand(versionCmd)
}
