package javascript

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type redirectTestTransport func(*http.Request) (*http.Response, error)

func (f redirectTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Keep Go's real header forwarding and redirect machinery; replace only the
// wire transport so no credential is sent over an actual network. S05.
func TestFetchClientBlocksCredentialRedirectsBeforeSecondRequest(t *testing.T) {
	for _, target := range []string{"http://8.8.8.8/next", "https://1.1.1.1/next"} {
		client := newSafeHTTPClient()
		calls := 0
		client.Transport = redirectTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{target}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		})
		req, _ := http.NewRequest("GET", "https://8.8.8.8/start", nil)
		req.Header.Set("Authorization", "Bearer synthetic-secret")
		req.Header.Set("X-API-Key", "synthetic-custom-secret")
		response, err := client.Do(req)
		if response != nil {
			response.Body.Close()
		}
		if err == nil || calls != 1 {
			t.Fatalf("credential redirect reached second request: target=%s calls=%d err=%v", target, calls, err)
		}
	}
}

func TestValidateURLBlocksPrivateAddresses(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1",
		"http://127.0.0.1:8080/path",
		"http://[::1]/path",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1",
		"http://192.168.1.1",
		"http://172.16.0.1",
		"http://100.100.100.200/latest/meta-data/",
		"http://[::ffff:100.100.100.200]/latest/meta-data/",
		"http://198.18.0.1",
		"https://user:password@example.com",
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
