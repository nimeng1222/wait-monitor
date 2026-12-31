package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/wait/wait/utils"
)

func TestVersionCommandPrintsInjectedVersion(t *testing.T) {
	oldVersion := utils.CurrentVersion
	utils.CurrentVersion = "0.1.87"
	t.Cleanup(func() {
		utils.CurrentVersion = oldVersion
		RootCmd.SetOut(nil)
		RootCmd.SetArgs(nil)
	})

	var out bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetArgs([]string{"version"})
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "0.1.87" {
		t.Fatalf("version output = %q, want 0.1.87", got)
	}
}
