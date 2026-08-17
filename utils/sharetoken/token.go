package sharetoken

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
)

const (
	EntropyBytes  = 32
	EncodedLength = 43
)

// Generate returns a canonical, unpadded base64url token with 256 bits of entropy.
func Generate() (string, error) {
	random := make([]byte, EntropyBytes)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

func IsValid(token string) bool {
	if len(token) != EncodedLength {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != EntropyBytes {
		return false
	}
	return base64.RawURLEncoding.EncodeToString(decoded) == token
}

func Matches(candidate, stored string) bool {
	if !IsValid(candidate) || !IsValid(stored) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(stored)) == 1
}
