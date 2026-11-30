package geoip

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

// TestMaxMindUpdateDatabaseFailureDoesNotDeadlockOrCorruptFile verifies review-2026-11-30 P2-4:
// a failing or corrupt download must not leak s.mu and must not overwrite the existing file.
func TestMaxMindUpdateDatabaseFailureDoesNotDeadlockOrCorruptFile(t *testing.T) {
	origClient := mmdbHTTPClient
	origURL := GeoIpUrl
	t.Cleanup(func() {
		mmdbHTTPClient = origClient
		GeoIpUrl = origURL
	})

	dbPath := filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb")
	const originalBytes = "original-mmdb-placeholder"
	if err := os.WriteFile(dbPath, []byte(originalBytes), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := &MaxMindGeoIPService{dbFilePath: dbPath}
	GeoIpUrl = "https://example.invalid/GeoLite2-Country.mmdb"

	// 1. Non-200 response must fail without leaking s.mu.
	mmdbHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 Bad Gateway",
				Body:       io.NopCloser(strings.NewReader("bad gateway")),
				Request:    req,
			}, nil
		})}
	}
	if err := svc.UpdateDatabase(); err == nil {
		t.Fatal("expected HTTP 502 update to fail")
	}

	// Verify s.mu is NOT deadlocked after failure (Close acquires s.mu.Lock()).
	if err := svc.Close(); err != nil {
		t.Fatalf("Close after failed update failed: %v", err)
	}

	// 2. Corrupt MMDB payload must be rejected before replacing the existing file.
	mmdbHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("not-a-valid-maxmind-db")),
				Request:    req,
			}, nil
		})}
	}
	if err := svc.UpdateDatabase(); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid MMDB error, got %v", err)
	}
	got, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != originalBytes {
		t.Fatalf("corrupt download overwrote existing file: got %q, want %q", got, originalBytes)
	}
}

type closableStubProvider struct {
	closed atomic.Int32
}

func (p *closableStubProvider) Name() string                      { return "stub" }
func (p *closableStubProvider) GetGeoInfo(net.IP) (*GeoInfo, error) { return nil, nil }
func (p *closableStubProvider) UpdateDatabase() error             { return nil }
func (p *closableStubProvider) Close() error {
	p.closed.Add(1)
	return nil
}

// TestSetCurrentProviderClosesReplacedProvider verifies review-2026-11-30 P2-4.
func TestSetCurrentProviderClosesReplacedProvider(t *testing.T) {
	prev := currentProvider()
	t.Cleanup(func() { setCurrentProvider(prev) })

	first := &closableStubProvider{}
	second := &closableStubProvider{}

	setCurrentProvider(first)
	setCurrentProvider(second)

	if first.closed.Load() != 1 {
		t.Fatalf("replaced provider Close() count = %d, want 1", first.closed.Load())
	}
	if second.closed.Load() != 0 {
		t.Fatalf("active provider was unexpectedly closed")
	}
}
