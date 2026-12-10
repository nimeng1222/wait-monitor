package models

import (
	"encoding/json"
	"strings"
	"testing"
)

// review-2026-12-10: verify credential fields are never serialized to JSON.
func TestCredentialFieldsOmittedFromJSON(t *testing.T) {
	client := Client{
		UUID:  "node-1",
		Token: "super-secret-agent-token",
		Name:  "web-1",
	}
	clientJSON, err := json.Marshal(client)
	if err != nil {
		t.Fatalf("marshal client: %v", err)
	}
	if strings.Contains(string(clientJSON), "super-secret-agent-token") || strings.Contains(string(clientJSON), `"token"`) {
		t.Fatalf("Client.Token leaked into JSON: %s", clientJSON)
	}

	user := User{
		UUID:      "user-1",
		Username:  "admin",
		Passwd:    "$2a$12$secretbcryptvalue",
		TwoFactor: "JBSWY3DPEHPK3PXP",
	}
	userJSON, err := json.Marshal(user)
	if err != nil {
		t.Fatalf("marshal user: %v", err)
	}
	for _, secret := range []string{"$2a$12$secretbcryptvalue", `"passwd"`, "JBSWY3DPEHPK3PXP", `"two_factor"`} {
		if strings.Contains(string(userJSON), secret) {
			t.Fatalf("User secret %q leaked into JSON: %s", secret, userJSON)
		}
	}
}

// review-2026-12-10: verify StringArray.Scan accepts both []byte and string.
func TestStringArrayScanAcceptsBytesAndString(t *testing.T) {
	var fromBytes StringArray
	if err := fromBytes.Scan([]byte(`["a","b"]`)); err != nil {
		t.Fatalf("Scan([]byte) failed: %v", err)
	}
	if len(fromBytes) != 2 || fromBytes[0] != "a" || fromBytes[1] != "b" {
		t.Fatalf("unexpected []byte scan result: %#v", fromBytes)
	}

	var fromString StringArray
	if err := fromString.Scan(`["x","y","z"]`); err != nil {
		t.Fatalf("Scan(string) failed: %v", err)
	}
	if len(fromString) != 3 || fromString[0] != "x" || fromString[2] != "z" {
		t.Fatalf("unexpected string scan result: %#v", fromString)
	}

	var fromNil StringArray
	if err := fromNil.Scan(nil); err != nil {
		t.Fatalf("Scan(nil) failed: %v", err)
	}
	if fromNil != nil {
		t.Fatalf("expected nil slice from Scan(nil), got %#v", fromNil)
	}

	var invalid StringArray
	if err := invalid.Scan(12345); err == nil {
		t.Fatal("expected error scanning unsupported type")
	}
}
