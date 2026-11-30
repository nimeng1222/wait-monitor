package geoip

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/config"
)

var CurrentProvider GeoIPService
var providerMu sync.RWMutex
var geoCache *cache.Cache

type GeoInfo struct {
	ISOCode string
	Name    string
}

func init() {
	setCurrentProvider(&EmptyProvider{})
	geoCache = cache.New(48*time.Hour, 1*time.Hour)
}

// GeoIPService 接口定义了获取地理位置信息的核心方法。
// 任何实现此接口的类型都可以作为地理位置服务提供者。
type GeoIPService interface {
	Name() string

	GetGeoInfo(ip net.IP) (*GeoInfo, error)

	UpdateDatabase() error

	Close() error
}

func GetRegionUnicodeEmoji(isoCode string) string {
	if len(isoCode) != 2 {
		return ""
	}
	isoCode = strings.ToUpper(isoCode)

	if !unicode.IsLetter(rune(isoCode[0])) || !unicode.IsLetter(rune(isoCode[1])) {
		return ""
	}

	rune1 := rune(0x1F1E6 + (rune(isoCode[0]) - 'A'))
	rune2 := rune(0x1F1E6 + (rune(isoCode[1]) - 'A'))
	return string(rune1) + string(rune2)
}

func InitGeoIp() error {
	conf, err := config.GetMany(map[string]any{
		config.GeoIpEnabledKey:  false,
		config.GeoIpProviderKey: "mmdb",
	})
	if err != nil {
		setCurrentProvider(&EmptyProvider{})
		return fmt.Errorf("failed to get configuration for GeoIP: %w", err)
	}
	if !conf[config.GeoIpEnabledKey].(bool) {
		setCurrentProvider(&EmptyProvider{})
		return nil
	}
	switch conf[config.GeoIpProviderKey].(string) {
	case "mmdb":
		NewCurrentProvider, err := NewMaxMindGeoIPService()
		if err != nil {
			slog.Error("Failed to initialize MaxMind GeoIP service: " + err.Error())
		}
		if NewCurrentProvider != nil {
			setCurrentProvider(NewCurrentProvider)
			return nil
		} else {
			setCurrentProvider(&EmptyProvider{})
			return fmt.Errorf("failed to initialize MaxMind GeoIP service, using EmptyProvider instead")
		}
	case "ip-api":
		setCurrentProvider(&EmptyProvider{})
		return fmt.Errorf("plaintext GeoIP provider is disabled; use local MMDB or an HTTPS provider")
	case "geojs":
		NewCurrentProvider, err := NewGeoJSService()
		if err != nil {
			slog.Error("Failed to initialize GeoJS service: " + err.Error())
		}
		if NewCurrentProvider != nil {
			setCurrentProvider(NewCurrentProvider)
			slog.Info("Using geojs.io as GeoIP provider.")
			return nil
		} else {
			setCurrentProvider(&EmptyProvider{})
			return fmt.Errorf("failed to initialize GeoJS service, using EmptyProvider instead")
		}
	case "ipinfo":
		NewCurrentProvider, err := NewIPInfoService()
		if err != nil {
			slog.Error("Failed to initialize IPInfo service: " + err.Error())
		}
		if NewCurrentProvider != nil {
			setCurrentProvider(NewCurrentProvider)
			slog.Info("Using ipinfo.io as GeoIP provider.")
			return nil
		} else {
			setCurrentProvider(&EmptyProvider{})
			return fmt.Errorf("failed to initialize IPInfo service, using EmptyProvider instead")
		}
	case "", "empty":
		setCurrentProvider(&EmptyProvider{})
		return nil
	default:
		setCurrentProvider(&EmptyProvider{})
		return fmt.Errorf("unsupported GeoIP provider %q", conf[config.GeoIpProviderKey].(string))
	}
}

func GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	provider := currentProvider()
	providerName := provider.Name()
	cacheKey := providerName + ":" + ip.String()

	if cachedInfo, found := geoCache.Get(cacheKey); found {
		//log.Println("GeoIP cache hit for", cacheKey)
		return cachedInfo.(*GeoInfo), nil
	}

	info, err := provider.GetGeoInfo(ip)
	if err == nil && info != nil {
		//log.Println("GeoIP cache miss for", cacheKey)
		geoCache.Set(cacheKey, info, cache.DefaultExpiration)
	}
	return info, err
}

func UpdateDatabase() error {
	err := currentProvider().UpdateDatabase()
	if err == nil {
		geoCache.Flush()
		slog.Info("GeoIP cache cleared due to database update.")
	}
	return err
}

// Serialize provider publication with runtime lookups while settings reload
// asynchronously. A lookup retains one consistent provider. review-2026-10-24 S06
func setCurrentProvider(provider GeoIPService) {
	providerMu.Lock()
	old := CurrentProvider
	CurrentProvider = provider
	providerMu.Unlock()
	// review-2026-11-30 P2-4: close replaced provider to release mmaps / handles.
	if old != nil && old != provider {
		_ = old.Close()
	}
}

func currentProvider() GeoIPService {
	providerMu.RLock()
	provider := CurrentProvider
	providerMu.RUnlock()
	if provider == nil {
		return &EmptyProvider{}
	}
	return provider
}
