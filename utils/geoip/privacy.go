package geoip

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/utils/httpguard"
)

// requireExternalGeoIP protects each actual lookup, including providers left
// over from older configurations or an asynchronous provider reload. Private
// and special-purpose node addresses never leave the hub. review-2026-10-24 S06
func requireExternalGeoIP(ip net.IP) error {
	if !config.Initialized() {
		return fmt.Errorf("external GeoIP lookup is disabled")
	}
	// Read consent from storage so an earlier concurrent cache fill cannot
	// re-enable an external lookup after the administrator opts out.
	values, err := config.GetMany(map[string]any{config.GeoIpAllowExternalKey: nil, config.GeoIpEnabledKey: nil})
	if err != nil || values[config.GeoIpAllowExternalKey] != true || values[config.GeoIpEnabledKey] != true {
		return fmt.Errorf("external GeoIP lookup requires explicit consent")
	}
	if httpguard.IsForbiddenIP(ip) {
		return fmt.Errorf("non-public IP addresses cannot be sent to an external GeoIP service")
	}
	return nil
}

func newGeoIPHTTPClient() *http.Client {
	client := httpguard.NewCredentialClient(5 * time.Second)
	// The requested node IP is part of the URL. Do not disclose it to a
	// redirect target, even when no Authorization header is present.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}
