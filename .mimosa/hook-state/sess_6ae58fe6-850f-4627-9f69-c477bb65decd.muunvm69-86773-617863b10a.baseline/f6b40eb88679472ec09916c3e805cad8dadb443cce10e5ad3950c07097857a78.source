package javascript

import (
	"strings"
	"testing"
)

func TestValidateURLBlocksPrivateAddresses(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1",
		"http://127.0.0.1:8080/path",
		"http://[::1]/path",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1",
		"http://192.168.1.1",
		"http://172.16.0.1",
		"ftp://example.com",
		"file:///etc/passwd",
	}
	for _, u := range blocked {
		if err := validateURL(u); err == nil {
			t.Errorf("expected %q to be blocked, but it was allowed", u)
		}
	}
}

func TestValidateURLAllowsPublicHTTP(t *testing.T) {
	originalLookupHost := lookupHost
	lookupHost = func(host string) ([]string, error) {
		return []string{"93.184.216.34"}, nil
	}
	t.Cleanup(func() {
		lookupHost = originalLookupHost
	})

	allowed := []string{
		"https://example.com",
		"http://example.com/path?q=1",
	}
	for _, u := range allowed {
		if err := validateURL(u); err != nil {
			t.Errorf("expected %q to be allowed, got error: %v", u, err)
		}
	}
}

func TestNewSafeHTTPClientHasTimeout(t *testing.T) {
	client := newSafeHTTPClient()
	if client.Timeout == 0 {
		t.Error("expected safe HTTP client to have a non-zero timeout")
	}
	if client.CheckRedirect == nil {
		t.Error("expected safe HTTP client to have a redirect checker")
	}
}

func TestReadResponseBodyWithLimitRejectsOversizedResponse(t *testing.T) {
	body, err := readResponseBodyWithLimit(strings.NewReader("abcdef"), 5)
	if err == nil {
		t.Fatalf("expected oversized response body to be rejected, got body=%q", string(body))
	}
	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("expected limit error, got %v", err)
	}
}
