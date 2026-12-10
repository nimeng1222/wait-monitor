package synthetic

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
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
	"unicode"

	"github.com/wait/wait/database/models"
	dmonitoring "github.com/wait/wait/database/monitoring"
	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/secretstore"
)

const maxHTTPResponseBytes = 1 << 20

var (
	running                   sync.Map
	probeSlots                = make(chan struct{}, 32)
	notificationDispatchSlots = make(chan struct{}, 32)
	ErrProbeBusy              = errors.New("probe concurrency limit reached or check already running")
	notificationDeliveries    sync.Map
	deliveredUnconfirmed      sync.Map
	getOpenAIRelay            = dmonitoring.GetOpenAIRelay
	decryptOpenAIAPIKey       = secretstore.Decrypt
	newSyntheticHTTPClient    = httpguard.NewSafeClient
	// review-2026-11-30 P2-2: OpenAI relay probes carry Authorization Bearer credentials
	// and must refuse cross-origin redirects via httpguard.NewCredentialClient.
	newOpenAIHTTPClient = httpguard.NewCredentialClient
	dialPublicContext   = httpguard.PublicOnlyDialContext
	dnsLookupIPFn       = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	dnsLookupCNAMEFn = func(ctx context.Context, host string) (string, error) {
		return net.DefaultResolver.LookupCNAME(ctx, host)
	}
	dnsLookupTXTFn = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupTXT(ctx, host)
	}
	dnsLookupMXFn = func(ctx context.Context, host string) ([]*net.MX, error) {
		return net.DefaultResolver.LookupMX(ctx, host)
	}
	newTLSClientConfig     = func(serverName string) *tls.Config {
		return &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	// sendNotification 走 synthetic 专属 route source，并携带完整标识
	// （checkID 作为 rule id、incident id、去重键），使探测通知可以绑定
	// 独立于其它来源的渠道链，并让调用方能区分送达与抑制（R5）。
	sendNotification = func(notification dmonitoring.Notification) (messageSender.DeliveryStatus, error) {
		return messageSender.SendTextMessageRouted(messageSender.TextDelivery{
			Source:     models.NotificationRouteSourceSynthetic,
			RuleID:     strconv.FormatUint(uint64(notification.CheckID), 10),
			Title:      notification.Title,
			Message:    notification.Message,
			IncidentID: notification.IncidentID,
			DedupeKey:  notification.DedupeKey,
		})
	}
	confirmNotification = dmonitoring.ConfirmSyntheticNotification
)

// review-2026-11-30 P3: purge stale deliveredUnconfirmed entries once an
// incident resolves so retry bookkeeping does not accumulate indefinitely.
func init() {
	dmonitoring.RegisterIncidentResolvedHook(clearDeliveredUnconfirmed)
}

func clearDeliveredUnconfirmed(incidentID uint) {
	if incidentID == 0 {
		return
	}
	deliveredUnconfirmed.Range(func(key, value any) bool {
		if n, ok := value.(dmonitoring.Notification); ok && n.IncidentID == incidentID {
			deliveredUnconfirmed.Delete(key)
		}
		return true
	})
}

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
		if err := validatePublicDNSName(check.Target); err != nil {
			return err
		}
		if check.DNSRecordType == "" {
			check.DNSRecordType = "A"
		}
		switch check.DNSRecordType {
		case "A", "AAAA", "CNAME", "TXT", "MX":
		default:
			return fmt.Errorf("dns_record_type must be A, AAAA, CNAME, TXT, or MX")
		}
	case "openai":
		parsed, err := url.Parse(check.Target)
		if err != nil || parsed.Hostname() == "" || parsed.Scheme != "https" || parsed.User != nil {
			return fmt.Errorf("OpenAI target must be an HTTPS URL without credentials")
		}
		if check.OpenAIRelayID == 0 {
			return fmt.Errorf("relay_id is required for OpenAI checks")
		}
		check.Model = strings.TrimSpace(check.Model)
		if check.Model == "" || len(check.Model) > 255 {
			return fmt.Errorf("model must be between 1 and 255 characters")
		}
		if check.LatencyThresholdMS < 1 || check.LatencyThresholdMS > 300000 {
			return fmt.Errorf("latency_threshold_ms must be between 1 and 300000")
		}
		check.Method = http.MethodPost
	default:
		return fmt.Errorf("type must be http, tcp, dns, tls, or openai")
	}
	return nil
}

var forbiddenPrivateDNSSuffixes = []string{
	".local",
	".internal",
	".lan",
	".home.arpa",
	".localhost",
}

// validatePublicDNSName enforces public FQDN syntax and rejects IP literals and
// internal/private DNS suffixes to prevent DNS-based internal reconnaissance.
// review-2026-12-10 M-M1
func validatePublicDNSName(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 253 {
		return fmt.Errorf("DNS target must be a valid public domain name")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("DNS target must not contain whitespace or control characters")
		}
	}
	if strings.ContainsAny(trimmed, "/:@\\?#") {
		return fmt.Errorf("DNS target must be a valid public domain name")
	}
	host := strings.TrimSuffix(trimmed, ".")
	if host == "" || strings.HasPrefix(host, ".") || !strings.Contains(host, ".") {
		return fmt.Errorf("DNS target must be a valid public FQDN")
	}
	if net.ParseIP(host) != nil {
		return fmt.Errorf("DNS target must be a hostname, not an IP address")
	}
	lower := strings.ToLower(host)
	if lower == "localhost" {
		return fmt.Errorf("DNS target must not be an internal domain")
	}
	for _, suffix := range forbiddenPrivateDNSSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return fmt.Errorf("DNS target must not use an internal domain suffix")
		}
	}
	labels := strings.Split(lower, ".")
	if len(labels) < 2 {
		return fmt.Errorf("DNS target must be a valid public FQDN")
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("DNS target contains an invalid label")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("DNS target contains an invalid label")
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return fmt.Errorf("DNS target contains an invalid character")
			}
		}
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
	go pruneResultsLoop(ctx)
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
	// Oldest checks first prevents large fleets from starving behind busy probes.
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].LastCheckedAt.ToTime().Before(checks[j].LastCheckedAt.ToTime()) })
	now := time.Now()
	for _, check := range checks {
		if !check.Enabled || (!check.LastCheckedAt.ToTime().IsZero() && now.Before(check.LastCheckedAt.ToTime().Add(time.Duration(check.IntervalSeconds)*time.Second))) {
			continue
		}
		release, ok := acquireProbe(check.Id)
		if !ok {
			continue
		}
		go func(check models.SyntheticCheck) {
			defer release()
			if _, err := ExecuteAndRecord(ctx, check); err != nil {
				log.Printf("[synthetic] check %d failed to persist: %v", check.Id, err)
			}
		}(check)
	}
}

// review-2026-09-20 performance: manual and scheduled probes share bounded admission.
func acquireProbe(id uint) (func(), bool) {
	if _, loaded := running.LoadOrStore(id, struct{}{}); loaded {
		return nil, false
	}
	select {
	case probeSlots <- struct{}{}:
		return func() { <-probeSlots; running.Delete(id) }, true
	default:
		running.Delete(id)
		return nil, false
	}
}
func ExecuteByID(ctx context.Context, id uint) (models.SyntheticResult, error) {
	release, ok := acquireProbe(id)
	if !ok {
		return models.SyntheticResult{}, ErrProbeBusy
	}
	defer release()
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
		// review-2026-12-10: bound async notification dispatch goroutines.
		select {
		case notificationDispatchSlots <- struct{}{}:
			go func(n dmonitoring.Notification) {
				defer func() { <-notificationDispatchSlots }()
				if err := deliverNotification(n); err != nil {
					log.Printf("[synthetic] send notification failed: %v", err)
				}
			}(*notification)
		default:
			log.Printf("[synthetic] notification dispatch concurrency limit reached; skipping check %d", check.Id)
		}
	}
	return result, nil
}

func deliverNotification(notification dmonitoring.Notification) error {
	if notification.DedupeKey == "" {
		return fmt.Errorf("synthetic notification has no dedupe key")
	}
	if _, loaded := notificationDeliveries.LoadOrStore(notification.DedupeKey, struct{}{}); loaded {
		return nil
	}
	defer notificationDeliveries.Delete(notification.DedupeKey)

	delivered := notification
	if pending, sent := deliveredUnconfirmed.Load(notification.DedupeKey); sent {
		delivered = pending.(dmonitoring.Notification)
	} else {
		// R5: 只有真实送达才确认。被抑制（并发重复/冷却）时由持有 in-flight
		// 守卫的那次调用负责确认，本次不能提前上报成功。
		status, err := sendNotification(notification)
		if err != nil {
			return err
		}
		if status != messageSender.DeliveryDelivered {
			return nil
		}
		deliveredUnconfirmed.Store(notification.DedupeKey, notification)
	}
	if err := confirmNotification(delivered, time.Now()); err != nil {
		return err
	}
	deliveredUnconfirmed.Delete(notification.DedupeKey)
	return nil
}

func probe(ctx context.Context, check models.SyntheticCheck) models.SyntheticResult {
	started := time.Now()
	result := models.SyntheticResult{}
	var err error
	switch check.Type {
	case "http":
		result.CertificateEnds, err = probeHTTP(ctx, check)
	case "tcp":
		err = probeTCP(ctx, check.Target)
	case "dns":
		err = probeDNS(ctx, check)
	case "tls":
		result.CertificateEnds, err = probeTLS(ctx, check)
	case "openai":
		result = probeOpenAI(ctx, check)
	default:
		err = fmt.Errorf("unsupported probe type %q", check.Type)
	}
	result.LatencyMS = max(time.Since(started).Milliseconds(), 0)
	if check.Type == "openai" {
		if result.Success && result.LatencyMS > check.LatencyThresholdMS {
			result.Status = "slow"
			result.Message = "API request succeeded but exceeded the latency threshold"
		}
		return result
	}
	result.Success = err == nil
	if err != nil {
		result.Status = classifyProbeError(err)
		result.Message = err.Error()
	} else {
		result.Status = "healthy"
		result.Message = "Probe succeeded"
	}
	return result
}

// classifyProbeError separates an expiring certificate from a real service outage.
// Both stay Success=false so existing incident and notification behaviour is
// unchanged, but operators can filter and colour the two apart.
// review-2026-09-21 B2
func classifyProbeError(err error) string {
	var expiring certificateExpiringError
	if errors.As(err, &expiring) {
		return "cert_expiring"
	}
	return "service_error"
}

// certificateExpiringError marks a TLS handshake that succeeded while the leaf
// certificate sits inside the check's warning window.
type certificateExpiringError struct {
	expires time.Time
}

func (e certificateExpiringError) Error() string {
	return fmt.Sprintf("certificate expires at %s", e.expires.Format(time.RFC3339))
}

// certificateExpiryError applies the per-check warning window. now is injected so
// the boundary is deterministic under test. review-2026-09-21 B1
func certificateExpiryError(now, expires time.Time, warnDays int) error {
	if expires.Sub(now) <= time.Duration(warnDays)*24*time.Hour {
		return certificateExpiringError{expires: expires}
	}
	return nil
}

// probeHTTP returns the leaf certificate expiry when the target is HTTPS — also
// when the handshake fails verification (review-2026-09-24 P2). The expiry is
// informational only: tls_warn_days applies to tls checks alone, so recording it
// here cannot turn an available service into a failure.
// review-2026-09-21 B3
func probeHTTP(ctx context.Context, check models.SyntheticCheck) (models.LocalTime, error) {
	req, err := http.NewRequestWithContext(ctx, check.Method, check.Target, nil)
	if err != nil {
		return models.LocalTime{}, err
	}
	req.Header.Set("User-Agent", "wait-synthetic-monitor/1.0")
	response, err := newSyntheticHTTPClient(time.Duration(check.TimeoutSeconds) * time.Second).Do(req)
	if err != nil {
		return certificateEndsFromError(err), err
	}
	defer response.Body.Close()
	expires := peerCertificateExpiry(response)
	if response.StatusCode != check.ExpectedStatus {
		return expires, fmt.Errorf("unexpected HTTP status %d, expected %d", response.StatusCode, check.ExpectedStatus)
	}
	if check.ExpectedValue != "" && check.Method != http.MethodHead {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes+1))
		if err != nil {
			return expires, err
		}
		if len(body) > maxHTTPResponseBytes {
			return expires, fmt.Errorf("response body exceeds 1 MiB")
		}
		if !strings.Contains(string(body), check.ExpectedValue) {
			return expires, fmt.Errorf("response does not contain expected value")
		}
	}
	return expires, nil
}

// peerCertificateExpiry reports the leaf certificate's NotAfter. Plain HTTP
// produces the zero LocalTime, which serializes to null so the UI shows
// "unknown" rather than a fabricated date. Unverifiable TLS never reaches this
// path: probeHTTP recovers the expiry from the handshake error instead.
func peerCertificateExpiry(response *http.Response) models.LocalTime {
	if response.TLS == nil {
		return models.LocalTime{}
	}
	return leafCertificateEnds(response.TLS.PeerCertificates)
}

func leafCertificateEnds(certificates []*x509.Certificate) models.LocalTime {
	if len(certificates) == 0 {
		return models.LocalTime{}
	}
	return models.FromTime(certificates[0].NotAfter)
}

// certificateEndsFromError recovers the leaf expiry after a failed TLS
// handshake without weakening verification: default verification still rejects
// the peer, and crypto/tls attaches the unverified chain to
// *tls.CertificateVerificationError (e.g. for an already expired certificate),
// so the probe can record the date and stay a failure at the same time.
// review-2026-09-24 P2
func certificateEndsFromError(err error) models.LocalTime {
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return leafCertificateEnds(verifyErr.UnverifiedCertificates)
	}
	return models.LocalTime{}
}

type openAIRequest struct {
	Model     string          `json:"model"`
	Messages  []openAIMessage `json:"messages"`
	MaxTokens int             `json:"max_tokens"`
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIResponse struct {
	Choices []struct {
		Message json.RawMessage `json:"message"`
	} `json:"choices"`
}

func probeOpenAI(ctx context.Context, check models.SyntheticCheck) models.SyntheticResult {
	// Do not send a decrypted API key to legacy rows or hand-edited checks that
	// bypass relay normalization. review-2026-08-16 P2-26
	targetURL, parseErr := url.Parse(check.Target)
	if parseErr != nil || targetURL.Hostname() == "" || targetURL.Scheme != "https" || targetURL.User != nil {
		return openAIFailure("network_error", 0, "OpenAI relay must use HTTPS")
	}
	relay, err := getOpenAIRelay(check.OpenAIRelayID)
	if err != nil {
		return openAIFailure("service_error", 0, "Relay configuration is unavailable")
	}
	apiKey, err := decryptOpenAIAPIKey(relay.APIKeyCiphertext)
	if err != nil {
		return openAIFailure("auth_error", 0, "Relay API key cannot be decrypted")
	}
	body, err := json.Marshal(openAIRequest{
		Model:     check.Model,
		Messages:  []openAIMessage{{Role: "user", Content: "Reply with OK."}},
		MaxTokens: 1,
	})
	if err != nil {
		return openAIFailure("invalid_response", 0, "Failed to prepare API request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, check.Target, bytes.NewReader(body))
	if err != nil {
		return openAIFailure("network_error", 0, "Failed to prepare API request")
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wait-openai-monitor/1.0")

	response, err := newOpenAIHTTPClient(time.Duration(check.TimeoutSeconds) * time.Second).Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return openAIFailure("timeout", 0, "API request timed out")
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return openAIFailure("timeout", 0, "API request timed out")
		}
		return openAIFailure("network_error", 0, "API request failed")
	}
	defer response.Body.Close()
	result := classifyOpenAIResponse(response)
	result.HTTPStatus = response.StatusCode
	return result
}

func classifyOpenAIResponse(response *http.Response) models.SyntheticResult {
	statusCode := response.StatusCode
	body, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes+1))
	if err != nil || len(body) > maxHTTPResponseBytes {
		return openAIFailure("invalid_response", statusCode, "API response could not be read safely")
	}
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return openAIFailure("auth_error", statusCode, fmt.Sprintf("API authentication failed (HTTP %d)", statusCode))
	}
	if statusCode == http.StatusTooManyRequests {
		return openAIFailure("rate_limited", statusCode, "API rate limit exceeded (HTTP 429)")
	}
	if statusCode == http.StatusNotFound {
		return openAIFailure("model_unavailable", statusCode, "Model or endpoint is unavailable (HTTP 404)")
	}
	if statusCode < 200 || statusCode >= 300 {
		if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) && openAIErrorMentionsModel(body) {
			return openAIFailure("model_unavailable", statusCode, fmt.Sprintf("Model is unavailable (HTTP %d)", statusCode))
		}
		return openAIFailure("service_error", statusCode, fmt.Sprintf("API returned HTTP %d", statusCode))
	}
	var payload openAIResponse
	if err := json.Unmarshal(body, &payload); err != nil || !hasValidOpenAIChoice(payload) {
		return openAIFailure("invalid_response", statusCode, "API returned an invalid OpenAI response")
	}
	return models.SyntheticResult{Success: true, Status: "healthy", HTTPStatus: statusCode, Message: "API request succeeded"}
}

func hasValidOpenAIChoice(payload openAIResponse) bool {
	for _, choice := range payload.Choices {
		var message map[string]json.RawMessage
		if json.Unmarshal(choice.Message, &message) != nil {
			continue
		}
		if content, exists := message["content"]; exists && len(content) > 0 && string(content) != "null" {
			return true
		}
	}
	return false
}

func openAIErrorMentionsModel(body []byte) bool {
	if len(body) == 0 || len(body) > maxHTTPResponseBytes {
		return false
	}
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	text := strings.ToLower(payload.Error.Code + " " + payload.Error.Type + " " + payload.Error.Message)
	return strings.Contains(text, "model")
}

func openAIFailure(status string, httpStatus int, message string) models.SyntheticResult {
	return models.SyntheticResult{Success: false, Status: status, HTTPStatus: httpStatus, Message: message}
}

func probeTCP(ctx context.Context, target string) error {
	conn, err := dialPublicContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	return conn.Close()
}

func validateResolvedPublicHost(ctx context.Context, target string) error {
	clean := strings.TrimSuffix(strings.TrimSpace(target), ".")
	if err := validatePublicDNSName(clean); err != nil {
		return fmt.Errorf("DNS query failed")
	}
	ips, err := dnsLookupIPFn(ctx, clean)
	if err != nil {
		return fmt.Errorf("DNS query failed")
	}
	for _, ip := range ips {
		if httpguard.IsForbiddenIP(ip) {
			return fmt.Errorf("DNS query failed")
		}
	}
	return nil
}

func probeDNS(ctx context.Context, check models.SyntheticCheck) error {
	// review-2026-12-10 M-M1: reject non-public FQDNs, avoid leaking internal
	// hostname existence/banners, validate CNAME/MX targets, and never echo raw
	// resolved records into SyntheticResult.Message.
	if err := validatePublicDNSName(check.Target); err != nil {
		return fmt.Errorf("DNS query failed")
	}
	var values []string
	var err error
	switch check.DNSRecordType {
	case "A", "AAAA":
		var ips []net.IP
		ips, err = dnsLookupIPFn(ctx, check.Target)
		if err != nil {
			return fmt.Errorf("DNS query failed")
		}
		for _, ip := range ips {
			if httpguard.IsForbiddenIP(ip) {
				return fmt.Errorf("DNS query failed")
			}
			if (check.DNSRecordType == "A" && ip.To4() == nil) || (check.DNSRecordType == "AAAA" && ip.To4() != nil) {
				continue
			}
			values = append(values, ip.String())
		}
	case "CNAME":
		var value string
		value, err = dnsLookupCNAMEFn(ctx, check.Target)
		if err != nil {
			return fmt.Errorf("DNS query failed")
		}
		cleaned := strings.TrimSuffix(strings.TrimSpace(value), ".")
		if cleaned == "" {
			return fmt.Errorf("DNS query failed")
		}
		if err := validateResolvedPublicHost(ctx, cleaned); err != nil {
			return fmt.Errorf("DNS query failed")
		}
		values = append(values, cleaned)
	case "TXT":
		values, err = dnsLookupTXTFn(ctx, check.Target)
		if err != nil {
			return fmt.Errorf("DNS query failed")
		}
	case "MX":
		var records []*net.MX
		records, err = dnsLookupMXFn(ctx, check.Target)
		if err != nil {
			return fmt.Errorf("DNS query failed")
		}
		for _, record := range records {
			if record == nil {
				continue
			}
			cleaned := strings.TrimSuffix(strings.TrimSpace(record.Host), ".")
			if cleaned == "" {
				continue
			}
			if err := validateResolvedPublicHost(ctx, cleaned); err != nil {
				return fmt.Errorf("DNS query failed")
			}
			values = append(values, cleaned)
		}
	default:
		return fmt.Errorf("DNS query failed")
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
		return fmt.Errorf("DNS result does not contain expected value")
	}
	return nil
}

func probeTLS(ctx context.Context, check models.SyntheticCheck) (models.LocalTime, error) {
	host, _, _ := net.SplitHostPort(check.Target)
	conn, err := dialPublicContext(ctx, "tcp", check.Target)
	if err != nil {
		return models.LocalTime{}, err
	}
	tlsConn := tls.Client(conn, newTLSClientConfig(host))
	defer tlsConn.Close()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		// Verification failures abort before ConnectionState is filled, so an
		// expired or untrusted certificate's expiry comes from the error chain.
		certificates := tlsConn.ConnectionState().PeerCertificates
		if len(certificates) == 0 {
			return certificateEndsFromError(err), err
		}
		return leafCertificateEnds(certificates), err
	}
	certificates := tlsConn.ConnectionState().PeerCertificates
	if len(certificates) == 0 {
		return models.LocalTime{}, fmt.Errorf("server returned no certificates")
	}
	expires := certificates[0].NotAfter
	return models.FromTime(expires), certificateExpiryError(time.Now(), expires, check.TLSWarnDays)
}

func pruneResultsLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := dmonitoring.PruneResults(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[synthetic] prune results: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
