package systemupdate

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/blang/semver"
)

var stableMainTagPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// ReleaseAsset is a single GitHub release asset entry.
type ReleaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Release is the subset of GitHub release metadata used by the updater.
type Release struct {
	TagName     string         `json:"tag_name"`
	Draft       bool           `json:"draft"`
	Prerelease  bool           `json:"prerelease"`
	PublishedAt string         `json:"published_at"`
	HTMLURL     string         `json:"html_url"`
	Assets      []ReleaseAsset `json:"assets"`
}

func (r *Release) findAsset(name string) (ReleaseAsset, bool) {
	for _, asset := range r.Assets {
		if asset.Name == name {
			return asset, true
		}
	}
	return ReleaseAsset{}, false
}

// parseStableMainTag accepts only canonical stable main-line tags such as
// v0.1.86. Agent tags (agent-vX.Y.Z), prereleases and build metadata are not
// part of the wait-monitor upgrade channel.
func parseStableMainTag(tag string) (semver.Version, error) {
	if !stableMainTagPattern.MatchString(tag) {
		return semver.Version{}, fmt.Errorf("%w: tag %q must match vMAJOR.MINOR.PATCH", ErrInvalidVersion, tag)
	}
	parsed, err := semver.Parse(strings.TrimPrefix(tag, "v"))
	if err != nil {
		return semver.Version{}, fmt.Errorf("%w: %v", ErrInvalidVersion, err)
	}
	return parsed, nil
}

// parseRunningVersion parses utils.CurrentVersion (normally "0.1.86", without a v).
func parseRunningVersion(raw string) (semver.Version, error) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "v"), "V")
	if trimmed == "" {
		return semver.Version{}, fmt.Errorf("%w: empty running version", ErrInvalidVersion)
	}
	parsed, err := semver.Parse(trimmed)
	if err != nil {
		return semver.Version{}, fmt.Errorf("%w: running version %q: %v", ErrInvalidVersion, raw, err)
	}
	return parsed, nil
}

// normalizeTargetTag accepts a user-supplied version (with or without a v
// prefix) and returns the canonical tag form.
func normalizeTargetTag(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty version", ErrInvalidVersion)
	}
	if !strings.HasPrefix(trimmed, "v") {
		trimmed = "v" + trimmed
	}
	if _, err := parseStableMainTag(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

// CompareVersions compares two stable version strings (v prefix optional).
// It returns >0 when a is newer than b, 0 when equal and <0 when older.
func CompareVersions(a, b string) (int, error) {
	normalize := func(raw string) (semver.Version, error) {
		trimmed := strings.TrimSpace(raw)
		trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "v"), "V")
		parsed, err := semver.Parse(trimmed)
		if err != nil {
			return semver.Version{}, fmt.Errorf("%w: %q", ErrInvalidVersion, raw)
		}
		return parsed, nil
	}
	va, err := normalize(a)
	if err != nil {
		return 0, err
	}
	vb, err := normalize(b)
	if err != nil {
		return 0, err
	}
	return va.Compare(vb), nil
}

// selectLatestStableRelease ignores drafts, prereleases and non-main release
// lines (for example agent-v0.1.70), then picks the highest semver among the
// remaining formal releases.
func selectLatestStableRelease(releases []Release) (*Release, bool, error) {
	var best *Release
	var bestVersion semver.Version
	for i := range releases {
		release := &releases[i]
		if release.Draft || release.Prerelease {
			continue
		}
		version, err := parseStableMainTag(release.TagName)
		if err != nil {
			continue
		}
		if best == nil || version.Compare(bestVersion) > 0 {
			best = release
			bestVersion = version
		}
	}
	if best == nil {
		return nil, false, nil
	}
	return best, true, nil
}
