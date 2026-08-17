package factory

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNewHTTPClientHasBoundedPoolAndRejectsHTTPSDowngrade(t *testing.T) {
	client := NewHTTPClient(time.Second)
	transport, ok := client.Transport.(*boundedTransport)
	if !ok || transport.MaxConnsPerHost <= 0 || transport.MaxIdleConnsPerHost <= 0 || transport.maxResponseBytes != MaxResponseBytes {
		t.Fatalf("OAuth transport is not bounded: %#v", client.Transport)
	}
	from, _ := url.Parse("https://provider.example/token")
	to, _ := url.Parse("http://provider.example/cleartext")
	if err := client.CheckRedirect(&http.Request{URL: to}, []*http.Request{{URL: from}}); err == nil {
		t.Fatal("expected HTTPS downgrade redirect to be rejected")
	}
	crossOrigin, _ := url.Parse("https://other.example/token")
	if err := client.CheckRedirect(&http.Request{URL: crossOrigin}, []*http.Request{{URL: from}}); err == nil {
		t.Fatal("expected cross-origin OAuth redirect to be rejected")
	}
}

func TestDecodeJSONResponseRejectsOversizedBody(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", MaxResponseBytes+1))),
	}
	var dst map[string]any
	if err := DecodeJSONResponse(resp, &dst); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}
