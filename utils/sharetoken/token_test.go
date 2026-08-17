package sharetoken

import "testing"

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
