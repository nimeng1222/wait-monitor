package geoip

import (
	"fmt"
	"net"
	"net/http"
)

// IPAPIService retains the legacy identity so existing settings can be read,
// but the plaintext integration no longer sends node IPs over HTTP.
// review-2026-10-24 S06
type IPAPIService struct{ Client *http.Client }

func NewIPAPIService() (*IPAPIService, error) {
	return &IPAPIService{Client: newGeoIPHTTPClient()}, nil
}
func (s *IPAPIService) Name() string { return "ip-api.com" }
func (s *IPAPIService) GetGeoInfo(_ net.IP) (*GeoInfo, error) {
	return nil, fmt.Errorf("plaintext GeoIP provider is disabled; use local MMDB or an HTTPS provider")
}
func (s *IPAPIService) UpdateDatabase() error { return nil }
func (s *IPAPIService) Close() error          { return nil }
