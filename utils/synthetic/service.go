package synthetic

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/messageSender"
)

const maxHTTPResponseBytes = 1 << 20

var running sync.Map

// NormalizeAndValidate applies stable defaults and rejects configurations that
// could panic schedulers, create excessive work, or bypass outbound safeguards.
func NormalizeAndValidate(check *models.SyntheticCheck) error {
	check.Name = strings.TrimSpace(check.Name)
	check.Type = strings.ToLower(strings.TrimSpace(check.Type))
	check.Target = strings.TrimSpace(check.Target)
	check.Method = strings.ToUpper(strings.TrimSpace(check.Method))
	check.DNSRecordType = strings.ToUpper(strings.TrimSpace(check.DNSRecordType))
	if check.Name == "" || len(check.Name) > 255 {
		return fmt.Errorf("name must be between 1 and 255 characters")
	}
	if check.Target == "" || len(check.Target) > 2048 {
		return fmt.Errorf("target must be between 1 and 2048 characters")
	}
	if check.IntervalSeconds < 10 || check.IntervalSeconds > 86400 {
		return fmt.Errorf("interval_seconds must be between 10 and 86400")
	}
	if check.TimeoutSeconds < 1 || check.TimeoutSeconds > 30 || check.TimeoutSeconds >= check.IntervalSeconds {
		return fmt.Errorf("timeout_seconds must be between 1 and 30 and less than interval_seconds")
	}
	if check.FailureThreshold < 1 || check.FailureThreshold > 20 || check.RecoveryThreshold < 1 || check.RecoveryThreshold > 20 {
		return fmt.Errorf("failure_threshold and recovery_threshold must be between 1 and 20")
	}
	if check.CooldownSeconds < 0 || check.CooldownSeconds > 604800 {
		return fmt.Errorf("cooldown_seconds must be between 0 and 604800")
	}
	switch check.Type {
	case "http":
		parsed, err := url.Parse(check.Target)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
			return fmt.Errorf("HTTP target must be an http(s) URL without credentials")
		}
		if check.Method == "" {
			check.Method = http.MethodGet
		}
		if check.Method != http.MethodGet && check.Method != http.MethodHead {
			return fmt.Errorf("HTTP method must be GET or HEAD")
		}
		if check.ExpectedStatus == 0 {
			check.ExpectedStatus = http.StatusOK
		}
		if check.ExpectedStatus < 100 || check.ExpectedStatus > 599 {
			return fmt.Errorf("expected_status must be between 100 and 599")
		}
	case "tcp", "tls":
		if err := validateHostPort(check.Target); err != nil {
			return err
		}
		if check.Type == "tls" && (check.TLSWarnDays < 0 || check.TLSWarnDays > 3650) {
			return fmt.Errorf("tls_warn_days must be between 0 and 3650")
		}
	case "dns":
		if strings.ContainsAny(check.Target, "/:@") {
			return fmt.Errorf("DNS target must be a hostname")
		}
		if check.DNSRecordType == "" {
			check.DNSRecordType = "A"
		}
		switch check.DNSRecordType {
		case "A", "AAAA", "CNAME", "TXT", "MX":
		default:
			return fmt.Errorf("dns_record_type must be A, AAAA, CNAME, TXT, or MX")
		}
	default:
		return fmt.Errorf("type must be http, tcp, dns, or tls")
	}
	return nil
}

func validateHostPort(target string) error {
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("target must use host:port format: %w", err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("target port must be between 1 and 65535")
	}
	return nil
}

// Run starts the persistent scheduler. It queries the database each cycle so
// CRUD changes take effect without replacing tickers or leaking goroutines.
func Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	runDue(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runDue(ctx)
		}
	}
}

func runDue(ctx context.Context) {
	checks, err := dmonitoring.ListChecks()
	if err != nil {
		log.Printf("[synthetic] list checks failed: %v", err)
		return
	}
	now := time.Now()
	for _, check := range checks {
		if !check.Enabled || (!check.LastCheckedAt.ToTime().IsZero() && now.Before(check.LastCheckedAt.ToTime().Add(time.Duration(check.IntervalSeconds)*time.Second))) {
			continue
		}
		if _, loaded := running.LoadOrStore(check.Id, struct{}{}); loaded {
			continue
		}
		go func(check models.SyntheticCheck) {
			defer running.Delete(check.Id)
			if _, err := ExecuteAndRecord(ctx, check); err != nil {
				log.Printf("[synthetic] check %d failed to persist: %v", check.Id, err)
			}
		}(check)
	}
}

func ExecuteByID(ctx context.Context, id uint) (models.SyntheticResult, error) {
	check, err := dmonitoring.GetCheck(id)
	if err != nil {
		return models.SyntheticResult{}, err
	}
	return ExecuteAndRecord(ctx, check)
}

func ExecuteAndRecord(parent context.Context, check models.SyntheticCheck) (models.SyntheticResult, error) {
	if err := NormalizeAndValidate(&check); err != nil {
		return models.SyntheticResult{}, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(check.TimeoutSeconds)*time.Second)
	defer cancel()
	result := probe(ctx, check)
	notification, err := dmonitoring.RecordResult(check.Id, result, time.Now())
	if err != nil {
		return result, err
	}
	if notification != nil {
		go func(n dmonitoring.Notification) {
			if err := messageSender.SendTextMessage(n.Message, n.Title); err != nil {
				log.Printf("[synthetic] send notification failed: %v", err)
			}
		}(*notification)
	}
	return result, nil
}

func probe(ctx context.Context, check models.SyntheticCheck) models.SyntheticResult {
	started := time.Now()
	result := models.SyntheticResult{}
	var err error
	switch check.Type {
	case "http":
		err = probeHTTP(ctx, check)
	case "tcp":
		err = probeTCP(ctx, check.Target)
	case "dns":
		err = probeDNS(ctx, check)
	case "tls":
		result.CertificateEnds, err = probeTLS(ctx, check)
	default:
		err = fmt.Errorf("unsupported probe type %q", check.Type)
	}
	result.LatencyMS = max(time.Since(started).Milliseconds(), 0)
	result.Success = err == nil
	if err != nil {
		result.Message = err.Error()
	} else {
		result.Message = "Probe succeeded"
	}
	return result
}

func probeHTTP(ctx context.Context, check models.SyntheticCheck) error {
	req, err := http.NewRequestWithContext(ctx, check.Method, check.Target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "wait-synthetic-monitor/1.0")
	response, err := httpguard.NewSafeClient(time.Duration(check.TimeoutSeconds) * time.Second).Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != check.ExpectedStatus {
		return fmt.Errorf("unexpected HTTP status %d, expected %d", response.StatusCode, check.ExpectedStatus)
	}
	if check.ExpectedValue != "" && check.Method != http.MethodHead {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes+1))
		if err != nil {
			return err
		}
		if len(body) > maxHTTPResponseBytes {
			return fmt.Errorf("response body exceeds 1 MiB")
		}
		if !strings.Contains(string(body), check.ExpectedValue) {
			return fmt.Errorf("response does not contain expected value")
		}
	}
	return nil
}

func probeTCP(ctx context.Context, target string) error {
	conn, err := httpguard.PublicOnlyDialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	return conn.Close()
}

func probeDNS(ctx context.Context, check models.SyntheticCheck) error {
	var values []string
	var err error
	switch check.DNSRecordType {
	case "A", "AAAA":
		var ips []net.IP
		ips, err = net.DefaultResolver.LookupIP(ctx, "ip", check.Target)
		for _, ip := range ips {
			if (check.DNSRecordType == "A" && ip.To4() == nil) || (check.DNSRecordType == "AAAA" && ip.To4() != nil) {
				continue
			}
			if httpguard.IsForbiddenIP(ip) {
				return fmt.Errorf("DNS result contains a private/internal address")
			}
			values = append(values, ip.String())
		}
	case "CNAME":
		var value string
		value, err = net.DefaultResolver.LookupCNAME(ctx, check.Target)
		values = append(values, strings.TrimSuffix(value, "."))
	case "TXT":
		values, err = net.DefaultResolver.LookupTXT(ctx, check.Target)
	case "MX":
		var records []*net.MX
		records, err = net.DefaultResolver.LookupMX(ctx, check.Target)
		for _, record := range records {
			values = append(values, strings.TrimSuffix(record.Host, "."))
		}
	}
	if err != nil {
		return err
	}
	if len(values) == 0 {
		return fmt.Errorf("DNS query returned no %s records", check.DNSRecordType)
	}
	sort.Strings(values)
	if check.ExpectedValue != "" {
		wanted := strings.TrimSuffix(strings.TrimSpace(check.ExpectedValue), ".")
		for _, value := range values {
			if value == wanted {
				return nil
			}
		}
		return fmt.Errorf("DNS result %s does not contain expected value", strings.Join(values, ", "))
	}
	return nil
}

func probeTLS(ctx context.Context, check models.SyntheticCheck) (models.LocalTime, error) {
	host, _, _ := net.SplitHostPort(check.Target)
	conn, err := httpguard.PublicOnlyDialContext(ctx, "tcp", check.Target)
	if err != nil {
		return models.LocalTime{}, err
	}
	tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	defer tlsConn.Close()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return models.LocalTime{}, err
	}
	certificates := tlsConn.ConnectionState().PeerCertificates
	if len(certificates) == 0 {
		return models.LocalTime{}, fmt.Errorf("server returned no certificates")
	}
	expires := certificates[0].NotAfter
	if time.Until(expires) <= time.Duration(check.TLSWarnDays)*24*time.Hour {
		return models.FromTime(expires), fmt.Errorf("certificate expires at %s", expires.Format(time.RFC3339))
	}
	return models.FromTime(expires), nil
}
