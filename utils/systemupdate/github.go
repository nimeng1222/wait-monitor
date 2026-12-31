package systemupdate

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wait/wait/utils"
)

const (
	releaseRepoSlug        = "nimeng1222/wait-release"
	releaseChecksumsAsset  = "SHA256SUMS.txt"
	signatureAssetSuffix   = ".sig"
	maxReleaseJSONBytes    = 4 << 20
	maxChecksumsBytes      = 256 << 10
	maxSignatureBytes      = 8 << 10
	maxMonitorBinaryBytes  = 200 << 20
	metadataRequestTimeout = 30 * time.Second
	downloadRequestTimeout = 10 * time.Minute
)

var (
	// Overridable in tests to point at an httptest TLS server.
	githubAPIBase      = "https://api.github.com"
	githubDownloadBase = "https://github.com"
	httpTransport      http.RoundTripper

	trustedUpdateHosts = map[string]struct{}{
		"github.com":                            {},
		"api.github.com":                        {},
		"objects.githubusercontent.com":         {},
		"release-assets.githubusercontent.com":  {},
		"github-releases.githubusercontent.com": {},
	}
)

func userAgent() string {
	return "wait-monitor-updater/" + utils.CurrentVersion
}

func newDefaultUpdateTransport() *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		cfg := tr.TLSClientConfig.Clone()
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		tr.TLSClientConfig = cfg
	}
	return tr
}

func isTrustedUpdateURL(parsed *url.URL) error {
	if parsed == nil || parsed.Scheme != "https" {
		return ErrInsecureURL
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if _, ok := trustedUpdateHosts[host]; ok && (port == "" || port == "443") {
		return nil
	}
	for _, configuredBase := range []string{githubAPIBase, githubDownloadBase} {
		baseURL, err := url.Parse(configuredBase)
		if err != nil || baseURL.Host == "" {
			continue
		}
		if strings.EqualFold(parsed.Host, baseURL.Host) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrUntrustedHost, parsed.Host)
}

func newHTTPClient(timeout time.Duration) *http.Client {
	transport := httpTransport
	if transport == nil {
		transport = newDefaultUpdateTransport()
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if err := isTrustedUpdateURL(req.URL); err != nil {
				return fmt.Errorf("refusing redirect to %s: %w", req.URL.Redacted(), err)
			}
			return nil
		},
	}
}

func doGet(ctx context.Context, client *http.Client, rawURL, accept string) (*http.Response, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	if err := isTrustedUpdateURL(parsed); err != nil {
		return nil, fmt.Errorf("%w: %q", err, rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return client.Do(req)
}

func classifyHTTPError(resp *http.Response, what string) error {
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%s: %w", what, ErrReleaseNotFound)
	case http.StatusForbidden, http.StatusTooManyRequests:
		if resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("X-RateLimit-Remaining") == "0" {
			reset := resp.Header.Get("X-RateLimit-Reset")
			return fmt.Errorf("%s: %w (rate limit resets at unix %s)", what, ErrRateLimited, reset)
		}
		return fmt.Errorf("%s: %w (HTTP %d)", what, ErrAccessDenied, resp.StatusCode)
	default:
		return fmt.Errorf("%s: unexpected HTTP status %d", what, resp.StatusCode)
	}
}

// fetchReleases lists formal releases in the public mirror repository.
func fetchReleases(ctx context.Context) ([]Release, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataRequestTimeout)
	defer cancel()

	endpoint := fmt.Sprintf("%s/repos/%s/releases?per_page=100", githubAPIBase, releaseRepoSlug)
	resp, err := doGet(ctx, newHTTPClient(metadataRequestTimeout), endpoint, "application/vnd.github+json")
	if err != nil {
		if errors.Is(err, ErrInsecureURL) || errors.Is(err, ErrUntrustedHost) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: fetch releases: %v", ErrNetwork, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, classifyHTTPError(resp, "fetch releases")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseJSONBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read release metadata: %v", ErrNetwork, err)
	}
	if int64(len(body)) > maxReleaseJSONBytes {
		return nil, fmt.Errorf("%s: %w", "release metadata", ErrResponseTooLarge)
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("parse release metadata: %w", err)
	}
	return releases, nil
}

func downloadAssetToFile(ctx context.Context, rawURL, destPath string, maxBytes int64) error {
	ctx, cancel := context.WithTimeout(ctx, downloadRequestTimeout)
	defer cancel()

	resp, err := doGet(ctx, newHTTPClient(downloadRequestTimeout), rawURL, "application/octet-stream")
	if err != nil {
		if errors.Is(err, ErrInsecureURL) || errors.Is(err, ErrUntrustedHost) {
			return err
		}
		return fmt.Errorf("%w: download %s: %v", ErrNetwork, rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return classifyHTTPError(resp, "download asset")
	}

	f, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return mapPathError(err)
	}
	cleanup := true
	defer func() {
		_ = f.Close()
		if cleanup {
			_ = os.Remove(destPath)
		}
	}()

	buf := make([]byte, 64<<10)
	var total int64
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return fmt.Errorf("%s: %w (%d bytes)", rawURL, ErrResponseTooLarge, maxBytes)
			}
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return mapPathError(writeErr)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return fmt.Errorf("%w: download %s: %v", ErrNetwork, rawURL, readErr)
		}
	}
	if total == 0 {
		return fmt.Errorf("download %s: empty response", rawURL)
	}
	if err := f.Sync(); err != nil {
		return mapPathError(err)
	}
	if err := f.Close(); err != nil {
		return mapPathError(err)
	}
	cleanup = false
	return nil
}
