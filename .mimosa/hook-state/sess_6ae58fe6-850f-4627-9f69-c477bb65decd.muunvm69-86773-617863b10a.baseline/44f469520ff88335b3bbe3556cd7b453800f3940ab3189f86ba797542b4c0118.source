package clients

import (
	"strings"
	"testing"
)

// 本文件测试 client token 哈希化的纯逻辑（audit-M1），
// 不依赖 DB，验证 tokenStorageValue/tokenLookupCandidates 的正确性。

func TestTokenStorageValueHashesPlaintext(t *testing.T) {
	got := tokenStorageValue("my-secret-token")
	if !strings.HasPrefix(got, tokenHashPrefix) {
		t.Fatalf("expected hash to be prefixed with %q, got %q", tokenHashPrefix, got)
	}
	if got == "my-secret-token" {
		t.Fatal("expected token to be hashed, not stored as plaintext")
	}
	// 相同输入应产生相同哈希（确定性）
	if tokenStorageValue("my-secret-token") != got {
		t.Fatal("expected tokenStorageValue to be deterministic for same input")
	}
	// 不同输入应产生不同哈希
	if tokenStorageValue("another-token") == got {
		t.Fatal("expected different tokens to produce different hashes")
	}
}

func TestTokenStorageValueIdempotent(t *testing.T) {
	// 已哈希的值应原样返回（不二次哈希）
	once := tokenStorageValue("plain-token")
	twice := tokenStorageValue(once)
	if once != twice {
		t.Fatalf("double-hashing changed value: %q -> %q", once, twice)
	}
}

func TestTokenStorageValueEmpty(t *testing.T) {
	if tokenStorageValue("") != "" {
		t.Fatal("expected empty token to map to empty string")
	}
}

func TestTokenLookupCandidates(t *testing.T) {
	// 明文 token：候选值应含哈希值和原值（兼容未迁移数据）
	candidates := tokenLookupCandidates("plain-token")
	if len(candidates) != 2 {
		t.Fatalf("expected 2 candidates for plaintext token, got %d: %v", len(candidates), candidates)
	}
	if candidates[0] == "plain-token" {
		t.Fatal("expected hash candidate first, plaintext second")
	}
	// 候选值应包含哈希结果
	if candidates[0] != tokenStorageValue("plain-token") {
		t.Fatal("first candidate should be the hashed value")
	}

	// 已哈希 token 是数据库存储格式，不是可提交的凭据；必须拒绝 pass-the-hash。
	hashed := tokenStorageValue("plain-token")
	hashedCandidates := tokenLookupCandidates(hashed)
	if hashedCandidates != nil {
		t.Fatalf("expected no candidates for stored digest, got %v", hashedCandidates)
	}

	// 空 token：无候选值
	if candidates := tokenLookupCandidates(""); candidates != nil {
		t.Fatalf("expected nil candidates for empty token, got %v", candidates)
	}
}

func TestTokenMatchesAcceptsPlaintextAndRejectsStoredDigest(t *testing.T) {
	plain := "plain-token"
	hashed := tokenStorageValue(plain)

	if !TokenMatches(hashed, plain) {
		t.Fatal("expected plaintext credential to match hashed storage")
	}
	if !TokenMatches(plain, plain) {
		t.Fatal("expected plaintext credential to match legacy plaintext storage")
	}
	if TokenMatches(hashed, hashed) {
		t.Fatal("stored digest must not be accepted as a presented credential")
	}
}
