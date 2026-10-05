package cmd

import (
	"strings"
	"testing"
)

func TestReadPasswordLineDoesNotTrimPasswordWhitespace(t *testing.T) {
	got, err := readPasswordLine(strings.NewReader("  secret value  \n"))
	if err != nil {
		t.Fatalf("read password: %v", err)
	}
	if got != "  secret value  " {
		t.Fatalf("password = %q", got)
	}
}

func TestRunChpasswdRequiresExplicitUserAndStdin(t *testing.T) {
	oldUser, oldStdin := ChpasswdUsername, ChpasswdPasswordStdin
	t.Cleanup(func() {
		ChpasswdUsername = oldUser
		ChpasswdPasswordStdin = oldStdin
	})

	ChpasswdUsername = ""
	ChpasswdPasswordStdin = true
	if err := runChpasswd(ChpasswdCmd); err == nil || !strings.Contains(err.Error(), "--user") {
		t.Fatalf("missing user error = %v", err)
	}
	ChpasswdUsername = "admin"
	ChpasswdPasswordStdin = false
	if err := runChpasswd(ChpasswdCmd); err == nil || !strings.Contains(err.Error(), "--password-stdin") {
		t.Fatalf("missing password-stdin error = %v", err)
	}
}
