package proxytrust

import (
	"reflect"
	"testing"
)

func TestTrustedProxiesFromEnvAndPeerMatching(t *testing.T) {
	t.Setenv(EnvTrustProxyHeaders, "")
	t.Setenv(EnvTrustedProxies, "")

	if got := TrustedProxiesFromEnv(); got != nil {
		t.Fatalf("expected nil when unset, got %v", got)
	}
	if !IsTrustedProxyPeer("127.0.0.1:443") || !IsTrustedProxyPeer("[::1]:443") {
		t.Fatal("expected loopback to be trusted when WAIT_TRUSTED_PROXIES is unset")
	}
	if IsTrustedProxyPeer("10.0.0.1:443") || IsTrustedProxyPeer("192.168.1.1:443") || IsTrustedProxyPeer("") {
		t.Fatal("expected RFC1918 and empty remoteAddr to be untrusted by default")
	}

	t.Setenv(EnvTrustedProxies, "10.0.0.0/8, bad-entry, 172.16.0.5")
	want := []string{"10.0.0.0/8", "172.16.0.5"}
	if got := TrustedProxiesFromEnv(); !reflect.DeepEqual(got, want) {
		t.Fatalf("TrustedProxiesFromEnv() = %v, want %v", got, want)
	}
	if !IsTrustedProxyPeer("10.1.2.3:9999") || !IsTrustedProxyPeer("172.16.0.5:80") {
		t.Fatal("expected configured proxies to match")
	}
	if IsTrustedProxyPeer("127.0.0.1:9999") {
		t.Fatal("expected loopback not to match when explicit WAIT_TRUSTED_PROXIES excludes it")
	}
	if ParseForwardedProto("https, http") != "https" || ParseForwardedProto("http, https") != "http" || ParseForwardedProto("ftp") != "" {
		t.Fatal("ParseForwardedProto mismatch")
	}
}
