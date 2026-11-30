package sharetoken

import (
	"strings"
	"testing"
)

func TestGenerateReturnsCanonical256BitToken(t *testing.T) {
	first, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	second, err := Generate()
	if err != nil {
		t.Fatalf("Generate second token: %v", err)
	}
	if !IsValid(first) || len(first) != EncodedLength {
		t.Fatalf("generated token is not canonical: len=%d", len(first))
	}
	if first == second {
		t.Fatal("two generated tokens unexpectedly match")
	}
}

func TestValidationAndMatchingRejectMalformedTokens(t *testing.T) {
	valid, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, token := range []string{"", "short", valid + "=", valid[:len(valid)-1] + "!"} {
		if IsValid(token) {
			t.Errorf("IsValid(%q) = true", token)
		}
		if Matches(token, valid) || Matches(valid, token) {
			t.Errorf("Matches accepted malformed token %q", token)
		}
	}
	if !Matches(valid, valid) {
		t.Fatal("Matches rejected identical valid tokens")
	}
}

// 哈希存储与历史明文兼容（review-2026-10-25 D3）。
func TestHashAndMatchesStored(t *testing.T) {
	token, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	hashed, err := Hash(token)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hashed, HashPrefix) || strings.Contains(hashed, token) {
		t.Fatalf("hash form invalid: %q", hashed)
	}
	if !MatchesStored(token, hashed) {
		t.Fatal("hashed storage rejected the issued token")
	}
	if MatchesStored(token, "") {
		t.Fatal("empty stored value must never match")
	}
	// 历史明文（升级前的行）仍然可用，否则已有分享链接会全部失效。
	if !MatchesStored(token, token) {
		t.Fatal("legacy plaintext storage must keep working")
	}
	// 其它令牌不得通过。
	other, _ := Generate()
	if MatchesStored(other, hashed) {
		t.Fatal("a different token matched the stored hash")
	}
	if _, err := Hash("not-a-token"); err == nil {
		t.Fatal("hashing a malformed token must fail")
	}
}
