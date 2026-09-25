package synthetic

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// TestMain initializes the application timezone before any test starts network
// goroutines: models.GetAppLocation assigns time.Local lazily
// (database/models/local_time.go:131), which the race detector flags against a
// concurrent time.Now() from a TLS connection teardown.
func TestMain(m *testing.M) {
	models.GetAppLocation()
	os.Exit(m.Run())
}

// review-2026-09-24 P2: when Go's TLS verification rejects a certificate (for
// example one that already expired) the probe must still record the leaf
// NotAfter so the UI can render "certificate expired". The probe itself must
// stay failed — verification may never be skipped or downgraded to a success.

type testPKI struct {
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
}

// newTestPKI builds a throwaway CA whose leaves are issued for 127.0.0.1 so the
// tests can run a real local TLS server without touching the network.
func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "wait-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testPKI{ca: ca, caKey: key}
}

func (p *testPKI) issueServerCert(t *testing.T, notBefore, notAfter time.Time) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "wait-test-leaf"},
		NotBefore:    notBefore.UTC().Truncate(time.Second),
		NotAfter:     notAfter.UTC().Truncate(time.Second),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, leaf
}

func (p *testPKI) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(p.ca)
	return pool
}

// startTLSServer serves raw TLS on 127.0.0.1 and returns the host:port target.
func startTLSServer(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if tlsConn, ok := conn.(*tls.Conn); ok {
					_ = tlsConn.Handshake()
				}
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	return listener.Addr().String()
}

// startHTTPSServer serves HTTP over TLS on 127.0.0.1 and returns the base URL.
func startHTTPSServer(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	// Rejected handshakes are the point of some tests; keep their alerts quiet.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL
}

// stubLocalDial lets probes reach the loopback test servers; production keeps
// rejecting private addresses through httpguard.
func stubLocalDial(t *testing.T) {
	t.Helper()
	original := dialPublicContext
	t.Cleanup(func() { dialPublicContext = original })
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	dialPublicContext = dialer.DialContext
}

// stubTLSClientConfig trusts the test CA so verification still runs and can fail
// on expiry alone; passing nil keeps system roots (an untrusted-chain scenario).
func stubTLSClientConfig(t *testing.T, rootCAs *x509.CertPool) {
	t.Helper()
	original := newTLSClientConfig
	t.Cleanup(func() { newTLSClientConfig = original })
	newTLSClientConfig = func(serverName string) *tls.Config {
		return &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12, RootCAs: rootCAs}
	}
}

// stubLocalHTTPSClient installs a real (non-stubbed) HTTP client that may reach
// loopback while keeping default TLS verification semantics.
func stubLocalHTTPSClient(t *testing.T, rootCAs *x509.CertPool) {
	t.Helper()
	original := newSyntheticHTTPClient
	t.Cleanup(func() { newSyntheticHTTPClient = original })
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	newSyntheticHTTPClient = func(timeout time.Duration) *http.Client {
		return &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext:       dialer.DialContext,
				DisableKeepAlives: true,
				TLSClientConfig:   &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12},
			},
		}
	}
}

func closedLoopbackTarget(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return target
}

func assertCertificateEnds(t *testing.T, got models.LocalTime, want *x509.Certificate) {
	t.Helper()
	if got.ToTime().IsZero() {
		t.Fatalf("certificate expiry missing, want leaf NotAfter %v", want.NotAfter)
	}
	if !got.ToTime().Equal(want.NotAfter) {
		t.Fatalf("certificate expiry = %v, want leaf NotAfter %v", got.ToTime(), want.NotAfter)
	}
}

func TestProbeTLSExpiredCertificateStillRecordsCertificateEnds(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	target := startTLSServer(t, cert)
	stubLocalDial(t)
	stubTLSClientConfig(t, pki.pool())

	check := models.SyntheticCheck{Type: "tls", Target: target, TLSWarnDays: 14, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if result.Success {
		t.Fatalf("an expired certificate must stay a failed probe: %#v", result)
	}
	if result.Status != "service_error" {
		t.Fatalf("status = %q, want service_error (failure semantics unchanged)", result.Status)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}

func TestProbeTLSValidCertificateRecordsEndsAndSucceeds(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
	target := startTLSServer(t, cert)
	stubLocalDial(t)
	stubTLSClientConfig(t, pki.pool())

	check := models.SyntheticCheck{Type: "tls", Target: target, TLSWarnDays: 14, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if !result.Success || result.Status != "healthy" {
		t.Fatalf("valid certificate probe must succeed: %#v", result)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}

func TestProbeTLSWarnWindowStillClassifiesCertExpiring(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-time.Hour), time.Now().Add(5*24*time.Hour))
	target := startTLSServer(t, cert)
	stubLocalDial(t)
	stubTLSClientConfig(t, pki.pool())

	check := models.SyntheticCheck{Type: "tls", Target: target, TLSWarnDays: 14, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if result.Success || result.Status != "cert_expiring" {
		t.Fatalf("expected a cert_expiring failure, got %#v", result)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}

// Verification failure must never become success: an untrusted chain with valid
// dates is still rejected — only the expiry may be reported alongside the error.
func TestProbeTLSUntrustedCertificateStillFailsVerification(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
	target := startTLSServer(t, cert)
	stubLocalDial(t)

	check := models.SyntheticCheck{Type: "tls", Target: target, TLSWarnDays: 14, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if result.Success || result.Status != "service_error" {
		t.Fatalf("an untrusted certificate must stay a failed probe: %#v", result)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}

// Non-TLS failures must not fabricate a certificate date.
func TestProbeTLSConnectionRefusedLeavesCertificateEndsEmpty(t *testing.T) {
	stubLocalDial(t)
	check := models.SyntheticCheck{Type: "tls", Target: closedLoopbackTarget(t), TLSWarnDays: 14, TimeoutSeconds: 5}
	result := probe(context.Background(), check)
	if result.Success {
		t.Fatal("connection refused must fail the probe")
	}
	if !result.CertificateEnds.ToTime().IsZero() {
		t.Fatalf("expected no certificate, got %v", result.CertificateEnds.ToTime())
	}
}

func TestProbeHTTPExpiredCertificateStillRecordsCertificateEnds(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	target := startHTTPSServer(t, cert)
	stubLocalHTTPSClient(t, pki.pool())

	check := models.SyntheticCheck{Type: "http", Target: target, Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
	ends, err := probeHTTP(context.Background(), check)
	if err == nil {
		t.Fatal("an expired certificate must fail the http probe")
	}
	assertCertificateEnds(t, ends, leaf)

	result := probe(context.Background(), check)
	if result.Success || result.Status != "service_error" {
		t.Fatalf("an expired certificate must stay a failed probe: %#v", result)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}

func TestProbeHTTPValidCertificateRecordsEndsAndSucceeds(t *testing.T) {
	pki := newTestPKI(t)
	cert, leaf := pki.issueServerCert(t, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
	target := startHTTPSServer(t, cert)
	stubLocalHTTPSClient(t, pki.pool())

	check := models.SyntheticCheck{Type: "http", Target: target, Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 5}
	ends, err := probeHTTP(context.Background(), check)
	if err != nil {
		t.Fatalf("probeHTTP error = %v", err)
	}
	assertCertificateEnds(t, ends, leaf)

	result := probe(context.Background(), check)
	if !result.Success || result.Status != "healthy" {
		t.Fatalf("valid certificate probe must succeed: %#v", result)
	}
	assertCertificateEnds(t, result.CertificateEnds, leaf)
}
