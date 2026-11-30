package geoip // 与 geoip.go 保持相同的包名，表示它们是同一个包的组成部分

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath" // 新增导入，用于处理文件路径
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/httpguard"
)

const (
	// review-2026-11-30 P2-4: bound GeoIP MMDB downloads in size and duration.
	maxMmdbDownloadBytes int64 = 64 << 20 // 64 MiB
	mmdbDownloadTimeout        = 30 * time.Second
)

// GeoIpUrl 是 MaxMind 数据库的下载地址。
var GeoIpUrl = "https://raw.githubusercontent.com/Loyalsoldier/geoip/release/GeoLite2-Country.mmdb"

// GeoIpFilePath 是本地存储 MaxMind 数据库的路径。
var GeoIpFilePath = "./data/GeoLite2-Country.mmdb"

// mmdbHTTPClient is a test seam defaulting to an SSRF-guarded HTTP client.
var mmdbHTTPClient = func() *http.Client {
	return httpguard.NewSafeClient(mmdbDownloadTimeout)
}

// GeoIpRecord 结构体定义了 MaxMind 数据库查询结果的原始结构。
// 它是 MaxMind 库特有的，用于从 .mmdb 文件中解析数据。
type GeoIpRecord struct {
	Country struct {
		ISOCode string            `maxminddb:"iso_code"`
		Names   map[string]string `maxminddb:"names"`
	} `maxminddb:"country"`
}

// MaxMindGeoIPService 是 GeoIPService 接口的一个具体实现，
// 它使用 MaxMind 数据库作为后端。
type MaxMindGeoIPService struct {
	// maxMindDBReader 内部持有的 MaxMind 数据库读取器实例。
	maxMindDBReader *maxminddb.Reader
	// dbFilePath 是 MaxMind 数据库文件的路径。
	dbFilePath string
	// mu 用于保护对 maxMindDBReader 的并发访问，确保线程安全。
	mu sync.RWMutex
}

// Name 返回服务的名称。
func (s *MaxMindGeoIPService) Name() string {
	return "MaxMind"
}

// NewMaxMindGeoIPService 创建并返回一个 MaxMindGeoIPService 实例。
// 它负责初始化服务，包括尝试加载或下载数据库。
func NewMaxMindGeoIPService() (*MaxMindGeoIPService, error) {
	dbFilePath := GeoIpFilePath
	service := &MaxMindGeoIPService{
		dbFilePath: dbFilePath,
	}

	// 确保数据目录存在
	if err := os.MkdirAll(filepath.Dir(dbFilePath), 0o700); err != nil {
		auditlog.Log("", "", "Failed to create data directory for MaxMind database: "+err.Error(), "error")
		return nil, fmt.Errorf("failed to create data directory for MaxMind database: %w", err)
	}

	// 检查数据库文件是否存在，如果不存在则尝试下载
	if _, err := os.Stat(dbFilePath); os.IsNotExist(err) {
		if err := service.UpdateDatabase(); err != nil {
			auditlog.Log("", "", "Failed to download initial MaxMind database: "+err.Error(), "error")
			return nil, fmt.Errorf("failed to download initial MaxMind database: %w", err)
		}
	}

	// 初始化或重新加载 MaxMind 数据库。
	if err := service.initialize(); err != nil {
		auditlog.Log("", "", "Failed to initialize MaxMind database: "+err.Error(), "error")
		return nil, fmt.Errorf("failed to initialize MaxMind database: %w", err)
	}
	return service, nil
}

// initialize 初始化或重新加载 MaxMind 数据库。
// 这是一个内部方法，供 NewMaxMindGeoIPService 和 UpdateDatabase 调用。
// 它会关闭现有连接（如果存在）并重新打开数据库文件。
func (s *MaxMindGeoIPService) initialize() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 如果已存在数据库读取器，则先关闭它。
	if s.maxMindDBReader != nil {
		s.maxMindDBReader.Close()
		s.maxMindDBReader = nil
	}

	// 尝试打开新的数据库文件。
	reader, err := maxminddb.Open(s.dbFilePath)
	if err != nil {
		return fmt.Errorf("error opening MaxMind database at %s: %w", s.dbFilePath, err)
	}
	s.maxMindDBReader = reader
	return nil
}

// GetGeoInfo 根据 IP 地址获取 MaxMind 的地理位置信息。
// 它查询 MaxMind 数据库并将其特有的 GeoIpRecord 转换为通用的 GeoInfo 结构体。
func (s *MaxMindGeoIPService) GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.maxMindDBReader == nil {
		return nil, fmt.Errorf("MaxMind database is not initialized or failed to open")
	}
	if ip == nil {
		return nil, fmt.Errorf("IP address cannot be nil")
	}

	var record GeoIpRecord // 使用原始的 GeoIpRecord 结构体来接收查询结果
	err := s.maxMindDBReader.Lookup(ip, &record)
	if err != nil {
		// 返回错误，但避免直接返回 maxminddb 库的内部错误，提供更友好的信息
		return nil, fmt.Errorf("error looking up IP %s in MaxMind database: %w", ip.String(), err)
	}

	// 将 MaxMind 的特定结构体转换为通用的 GeoInfo 结构体
	geoInfo := &GeoInfo{
		ISOCode: record.Country.ISOCode,
		// 尝试获取英文国家名称，如果不存在则使用 ISO 代码作为备用
		Name: record.Country.Names["en"],
	}
	if geoInfo.Name == "" && geoInfo.ISOCode != "" {
		geoInfo.Name = geoInfo.ISOCode // 如果没有英文名称，回退到 ISO 代码
	}
	return geoInfo, nil
}

// UpdateDatabase 实现了 GeoIPService 接口的 UpdateDatabase 方法。
// 它会下载最新的 GeoLite2-Country.mmdb 文件、在锁外校验有效性后原子替换并重新加载数据库。
// review-2026-11-30 P2-4: never hold s.mu across network/disk I/O or leak the lock on error.
func (s *MaxMindGeoIPService) UpdateDatabase() error {
	resp, err := mmdbHTTPClient().Get(GeoIpUrl)
	if err != nil {
		return fmt.Errorf("failed to initiate MaxMind database download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download MaxMind database: HTTP status %s", resp.Status)
	}
	if resp.ContentLength > maxMmdbDownloadBytes {
		return fmt.Errorf("MaxMind database download exceeds %d bytes limit", maxMmdbDownloadBytes)
	}

	dir := filepath.Dir(s.dbFilePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create data directory for MaxMind database update: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".geoip-*.mmdb.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary MaxMind database file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTemp := true
	defer func() {
		if cleanupTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to secure temporary MaxMind database file: %w", err)
	}

	written, err := io.Copy(tmpFile, io.LimitReader(resp.Body, maxMmdbDownloadBytes+1))
	closeErr := tmpFile.Close()
	if err != nil {
		return fmt.Errorf("failed to write MaxMind database file: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close temporary MaxMind database file: %w", closeErr)
	}
	if written > maxMmdbDownloadBytes {
		return fmt.Errorf("MaxMind database download exceeds %d bytes limit", maxMmdbDownloadBytes)
	}

	// Validate downloaded file via maxminddb.Open before touching live reader/file.
	newReader, err := maxminddb.Open(tmpPath)
	if err != nil {
		return fmt.Errorf("downloaded MaxMind database is invalid: %w", err)
	}
	keepReader := false
	defer func() {
		if !keepReader {
			_ = newReader.Close()
		}
	}()

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Rename(tmpPath, s.dbFilePath); err != nil {
		return fmt.Errorf("failed to replace MaxMind database file: %w", err)
	}
	cleanupTemp = false

	oldReader := s.maxMindDBReader
	s.maxMindDBReader = newReader
	keepReader = true
	if oldReader != nil {
		_ = oldReader.Close()
	}
	return nil
}

// Close 实现了 GeoIPService 接口的 Close 方法。
// 它关闭 MaxMind 数据库读取器，释放文件句柄和其他资源。
func (s *MaxMindGeoIPService) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.maxMindDBReader != nil {
		err := s.maxMindDBReader.Close()
		s.maxMindDBReader = nil // 清空读取器实例
		if err != nil {
			return fmt.Errorf("error closing MaxMind database: %w", err)
		}
	}
	log.Println("MaxMind GeoIP service closed.")
	return nil
}
