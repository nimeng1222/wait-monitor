package main

import (
	"log"
	"log/slog"

	"github.com/wait/wait/cmd"
	"github.com/wait/wait/utils"
	logutil "github.com/wait/wait/utils/log"
)

func main() {
	if utils.VersionHash == "unknown" {
		logutil.SetupGlobalLogger(slog.LevelDebug)
	} else {
		logutil.SetupGlobalLogger(slog.LevelInfo)
	}

	log.Printf("wait %s (hash: %s)", utils.CurrentVersion, utils.VersionHash)

	cmd.Execute()
}
