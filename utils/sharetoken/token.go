package sharetoken

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	EntropyBytes  = 32
	EncodedLength = 43

	// HashPrefix 标记存储形态：库里保存 sha256(token) 而非令牌本身，
	// 拿到配置表/备份也无法直接换出可用链接（review-2026-10-25 D3）。
	HashPrefix = "sha256:"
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

// Hash 返回令牌的存储形态（sha256:<hex>）。令牌本身是 256 位随机值，
// 直接哈希即可，无需加盐。
func Hash(token string) (string, error) {
	if !IsValid(token) {
		return "", errors.New("invalid share token")
	}
	sum := sha256.Sum256([]byte(token))
	return HashPrefix + hex.EncodeToString(sum[:]), nil
}

// MatchesStored 比较候选令牌与存储值。存储值可能是哈希（新格式），也可能是
// 历史部署遗留的明文令牌（升级兼容）；两种都做常量时间比较。
func MatchesStored(candidate, stored string) bool {
	if stored == "" {
		return false
	}
	if strings.HasPrefix(stored, HashPrefix) {
		if !IsValid(candidate) {
			return false
		}
		hashed, err := Hash(candidate)
		if err != nil {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(hashed), []byte(stored)) == 1
	}
	return Matches(candidate, stored)
}
