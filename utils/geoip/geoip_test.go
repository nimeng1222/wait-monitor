package geoip_test

import (
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/wait/wait/config"
	"github.com/wait/wait/utils/geoip"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// 测试GeoIP数据库的初始化和更新功能
func TestMmdb(t *testing.T) {
	requireLiveGeoIPTest(t)
	geoip.CurrentProvider, _ = geoip.NewMaxMindGeoIPService()
	testIpAddr(t)
}
func TestIpApi(t *testing.T) {
	provider, err := geoip.NewIPAPIService()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("legacy plaintext provider was not disabled")
	}
}

func TestGeojs(t *testing.T) {
	requireLiveGeoIPTest(t)
	geoip.CurrentProvider, _ = geoip.NewGeoJSService()
	testIpAddr(t)
}

func TestIpInfo(t *testing.T) {
	requireLiveGeoIPTest(t)
	geoip.CurrentProvider, _ = geoip.NewIPInfoService()
	testIpAddr(t)
}

func requireLiveGeoIPTest(t *testing.T) {
	t.Helper()
	if os.Getenv("WAIT_GEOIP_LIVE_TESTS") != "1" {
		t.Skip("live third-party GeoIP checks require WAIT_GEOIP_LIVE_TESTS=1")
	}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatal(err)
	}
	if err := config.SetMany(map[string]any{config.GeoIpEnabledKey: true, config.GeoIpAllowExternalKey: true}); err != nil {
		t.Fatal(err)
	}
}

type geoIPRoundTripFunc func(*http.Request) (*http.Response, error)

func (f geoIPRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// review-2026-10-24 S06: test each provider at the actual outbound boundary,
// including old provider instances retained after settings have changed.
func TestExternalGeoIPRequiresConsentAndPublicAddresses(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatal(err)
	}
	if err := config.Set(config.GeoIpEnabledKey, true); err != nil {
		t.Fatal(err)
	}
	ipinfo, _ := geoip.NewIPInfoService()
	geojs, _ := geoip.NewGeoJSService()
	legacy, _ := geoip.NewIPAPIService()
	calls := 0
	transport := geoIPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Scheme != "https" {
			t.Fatal("plaintext GeoIP request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"country":"US","country_code":"US"}`)), Request: req}, nil
	})
	ipinfo.Client.Transport, geojs.Client.Transport, legacy.Client.Transport = transport, transport, transport
	for _, provider := range []geoip.GeoIPService{ipinfo, geojs, legacy} {
		if _, err := provider.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
			t.Fatalf("%s queried without consent", provider.Name())
		}
	}
	if calls != 0 {
		t.Fatal("node IP left hub without consent")
	}
	if err := config.Set(config.GeoIpAllowExternalKey, true); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []geoip.GeoIPService{ipinfo, geojs} {
		for _, target := range []string{"10.0.0.1", "100.100.100.200", "127.0.0.1", "fd00::1", ""} {
			if _, err := provider.GetGeoInfo(net.ParseIP(target)); err == nil {
				t.Fatalf("%s accepted non-public target %s", provider.Name(), target)
			}
		}
	}
	if calls != 0 {
		t.Fatal("non-public node IP sent externally")
	}
	for _, provider := range []geoip.GeoIPService{ipinfo, geojs} {
		if info, err := provider.GetGeoInfo(net.ParseIP("8.8.8.8")); err != nil || info.ISOCode != "US" {
			t.Fatalf("opted-in lookup failed: %v", err)
		}
	}
	if calls != 2 {
		t.Fatalf("outbound requests=%d, want 2", calls)
	}
	if _, err := legacy.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("legacy plaintext provider was enabled")
	}
	// Keep the old cached config while storage says consent was withdrawn.
	config.GetAs[bool](config.GeoIpAllowExternalKey, false)
	if err := db.Model(&config.ConfigItem{}).Where("key = ?", config.GeoIpAllowExternalKey).Update("value", "false").Error; err != nil {
		t.Fatal(err)
	}
	for _, provider := range []geoip.GeoIPService{ipinfo, geojs} {
		if _, err := provider.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
			t.Fatal("stale consent permitted external lookup")
		}
	}
	if calls != 2 {
		t.Fatal("lookup continued after consent withdrawal")
	}
}

func TestGeoIPProviderReloadAndLookupCanRunConcurrently(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := config.SetDb(db); err != nil {
		t.Fatal(err)
	}
	if err := config.Set(config.GeoIpEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	if err := geoip.InitGeoIp(); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 10 {
		workers.Add(2)
		go func() {
			defer workers.Done()
			if err := geoip.InitGeoIp(); err != nil {
				t.Error(err)
			}
		}()
		go func() { defer workers.Done(); _, _ = geoip.GetGeoInfo(net.ParseIP("8.8.8.8")) }()
	}
	workers.Wait()
}
func testIpAddr(t *testing.T) {
	// IPv4
	ipaddr := "8.8.8.8"
	ip := net.ParseIP(ipaddr)
	record, err := geoip.GetGeoInfo(ip)
	if err != nil {
		t.Skipf("GeoIP provider unavailable for IP %s: %v", ipaddr, err)
		return
	}
	if record == nil {
		t.Skipf("GeoIP provider returned nil for IP %s", ipaddr)
		return
	}
	if record.ISOCode == "" && record.Name == "" {
		t.Errorf("Country information is missing for IP %s", ipaddr)
	}

	t.Logf("IPv4:[%s]%s - %s", ipaddr, record.ISOCode, record.Name)

	// IPv6
	ipaddr = "2001:4860:4860::8888"
	ip = net.ParseIP(ipaddr)
	record, err = geoip.GetGeoInfo(ip)
	if err != nil {
		t.Skipf("GeoIP provider unavailable for IPv6 %s: %v", ipaddr, err)
		return
	}
	if record == nil {
		t.Skipf("GeoIP provider returned nil for IPv6 %s", ipaddr)
		return
	}
	if record.ISOCode == "" && record.Name == "" {
		t.Errorf("Country information is missing for IPv6 %s", ipaddr)
	}
	t.Logf("IPv6:[%s]%s - %s", ipaddr, record.ISOCode, record.Name)
}

func TestUnicodeEmoji(t *testing.T) {
	ISOCode := "CN"
	emoji := geoip.GetRegionUnicodeEmoji(ISOCode)
	if emoji != "🇨🇳" {
		t.Errorf("Expected emoji for %s, got %s", ISOCode, emoji)
	}
	t.Logf("Emoji for %s: %s", ISOCode, emoji)
}

// review-2026-12-10: geojs and ipinfo cap HTTP response reads to 64 KiB so
// compromised or misbehaving external GeoIP endpoints cannot exhaust memory.
func TestExternalGeoIPCapsResponseBodySize(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SetDb(db); err != nil {
		t.Fatal(err)
	}
	if err := config.SetMany(map[string]any{config.GeoIpEnabledKey: true, config.GeoIpAllowExternalKey: true}); err != nil {
		t.Fatal(err)
	}

	oversizedJSON := `{"country":"` + strings.Repeat("A", 128<<10) + `","country_code":"US"}`
	transport := geoIPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(oversizedJSON)),
			Request:    req,
		}, nil
	})
	ipinfo, _ := geoip.NewIPInfoService()
	geojs, _ := geoip.NewGeoJSService()
	ipinfo.Client.Transport = transport
	geojs.Client.Transport = transport

	for _, provider := range []geoip.GeoIPService{ipinfo, geojs} {
		if _, err := provider.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
			t.Fatalf("%s accepted oversized (>64KiB) response body", provider.Name())
		}
	}
}
