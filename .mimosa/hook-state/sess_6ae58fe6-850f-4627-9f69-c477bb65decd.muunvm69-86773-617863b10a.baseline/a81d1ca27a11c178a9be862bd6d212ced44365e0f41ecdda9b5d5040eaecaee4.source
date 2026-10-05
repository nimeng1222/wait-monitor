package secretstore

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTripAndSecureKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	t.Setenv(keyFileEnv, path)
	t.Setenv(keyValueEnv, "")

	ciphertext, err := Encrypt("sk-test-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ciphertext, CipherPrefix) || strings.Contains(ciphertext, "sk-test-secret") {
		t.Fatalf("unexpected ciphertext %q", ciphertext)
	}
	plaintext, err := Decrypt(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if plaintext != "sk-test-secret" {
		t.Fatalf("plaintext = %q", plaintext)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key permissions = %#o", info.Mode().Perm())
	}
}

func TestDecryptRejectsTamperedCiphertext(t *testing.T) {
	t.Setenv(keyFileEnv, filepath.Join(t.TempDir(), "secret.key"))
	t.Setenv(keyValueEnv, "")
	ciphertext, err := Encrypt("secret")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(ciphertext, CipherPrefix))
	if err != nil {
		t.Fatal(err)
	}
	sealed[len(sealed)-1] ^= 1
	tampered := CipherPrefix + base64.RawStdEncoding.EncodeToString(sealed)
	if _, err := Decrypt(tampered); err == nil {
		t.Fatal("tampered ciphertext was accepted")
	}
}
