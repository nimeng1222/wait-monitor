package serverchan3

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// TestServerChan3BlocksPrivateEndpointAndWrapsError verifies review-2026-11-30 P1-6/P2-1.
func TestServerChan3BlocksPrivateEndpointAndWrapsError(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "")
	sender := &ServerChan3Sender{
		Addition: Addition{
			APIURL: "http://127.0.0.1:1/send",
		},
	}
	err := sender.SendTextMessage("hello", "title")
	if err == nil {
		t.Fatal("expected private ServerChan3 URL to be blocked")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("expected wrapped *url.Error, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected SSRF rejection, got %v", err)
	}
}
