package secretstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wait/wait/cmd/flags"
)

const (
	keySize = 32
	// CipherPrefix marks a value produced by Encrypt. Callers outside this
	// package use it to distinguish ciphertext from legacy plaintext.
	CipherPrefix   = "v1:"
	keyFileEnv     = "WAIT_SECRET_KEY_FILE"
	keyValueEnv    = "WAIT_SECRET_ENCRYPTION_KEY"
	defaultKeyFile = ".wait-secrets.key"
)

var keyFileMu sync.Mutex

func keyPath() string {
	if value := strings.TrimSpace(os.Getenv(keyFileEnv)); value != "" {
		return value
	}
	databaseFile := strings.TrimSpace(flags.DatabaseFile)
	if databaseFile == "" || databaseFile == ":memory:" {
		return filepath.Join("data", defaultKeyFile)
	}
	return filepath.Join(filepath.Dir(databaseFile), defaultKeyFile)
}

// KeyFilePath returns the key file used when no environment-provided key is
// configured. Backup code uses it to ensure encryption material is excluded.
func KeyFilePath() string {
	return keyPath()
}

func loadKey() ([]byte, error) {
	if encoded := strings.TrimSpace(os.Getenv(keyValueEnv)); encoded != "" {
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", keyValueEnv)
		}
		return key, nil
	}

	keyFileMu.Lock()
	defer keyFileMu.Unlock()
	path := keyPath()
	if key, err := readKeyFile(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create secret key directory: %w", err)
	}
	key := make([]byte, keySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate secret key: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return readKeyFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("create secret key file: %w", err)
	}
	if _, err := file.Write(key); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("write secret key file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("close secret key file: %w", err)
	}
	return key, nil
}

func readKeyFile(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("secret key file %s must contain exactly 32 bytes", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("secure secret key file: %w", err)
	}
	return key, nil
}

func Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", errors.New("secret must not be empty")
	}
	aead, err := newAEAD()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate encryption nonce: %w", err)
	}
	sealed := aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return CipherPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func Decrypt(ciphertext string) (string, error) {
	if !strings.HasPrefix(ciphertext, CipherPrefix) {
		return "", errors.New("unsupported encrypted secret format")
	}
	sealed, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(ciphertext, CipherPrefix))
	if err != nil {
		return "", errors.New("invalid encrypted secret encoding")
	}
	aead, err := newAEAD()
	if err != nil {
		return "", err
	}
	if len(sealed) < aead.NonceSize() {
		return "", errors.New("encrypted secret is truncated")
	}
	nonce, payload := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	plaintext, err := aead.Open(nil, nonce, payload, nil)
	if err != nil {
		return "", errors.New("encrypted secret authentication failed")
	}
	return string(plaintext), nil
}

func newAEAD() (cipher.AEAD, error) {
	key, err := loadKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize secret cipher: %w", err)
	}
	return cipher.NewGCM(block)
}
