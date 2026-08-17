package api

import (
	"testing"
	"time"

	"github.com/wait/wait/common"
)

func TestSanitizeClientReportDoesNotMutateOriginal(t *testing.T) {
	original := &common.Report{
		UUID: "client-1",
		CPU:  common.CPUReport{Usage: 0},
		GPU: &common.GPUDetailReport{
			Count: 1,
			DetailedInfo: []common.GPUDeviceInfo{
				{Name: "gpu-1"},
			},
		},
	}

	sanitized := sanitizeClientReport(original)
	if sanitized.UUID != "" {
		t.Fatalf("expected sanitized UUID to be redacted, got %q", sanitized.UUID)
	}
	if sanitized.CPU.Usage != 0 {
		t.Fatalf("expected zero CPU usage to remain zero, got %v", sanitized.CPU.Usage)
	}
	if original.UUID != "client-1" {
		t.Fatalf("expected original UUID to remain unchanged, got %q", original.UUID)
	}
	if original.CPU.Usage != 0 {
		t.Fatalf("expected original CPU usage to remain unchanged, got %v", original.CPU.Usage)
	}

	sanitized.GPU.DetailedInfo[0].Name = "changed"
	if original.GPU.DetailedInfo[0].Name != "gpu-1" {
		t.Fatalf("expected original GPU details to remain unchanged, got %q", original.GPU.DetailedInfo[0].Name)
	}
	sanitized.GPU.Models = append(sanitized.GPU.Models, "changed")
	if len(original.GPU.Models) != 0 {
		t.Fatalf("expected original GPU model fallback slice to remain unchanged, got %#v", original.GPU.Models)
	}
}

func TestGetHiddenClientUUIDMapCachedUsesTTLAndClonesResults(t *testing.T) {
	originalLoader := hiddenClientMapLoader
	originalNow := hiddenClientMapNow
	originalTTL := hiddenClientMapTTL
	defer func() {
		hiddenClientMapLoader = originalLoader
		hiddenClientMapNow = originalNow
		hiddenClientMapTTL = originalTTL
		hiddenClientMapCacheMu.Lock()
		hiddenClientMapCache = nil
		hiddenClientMapCacheExpiresAt = time.Time{}
		hiddenClientMapCacheMu.Unlock()
	}()

	hiddenClientMapCacheMu.Lock()
	hiddenClientMapCache = nil
	hiddenClientMapCacheExpiresAt = time.Time{}
	hiddenClientMapCacheMu.Unlock()

	base := time.Date(2026, 4, 19, 10, 0, 0, 0, time.UTC)
	current := base
	loads := 0
	hiddenClientMapTTL = time.Minute
	hiddenClientMapNow = func() time.Time { return current }
	hiddenClientMapLoader = func() (map[string]bool, error) {
		loads++
		return map[string]bool{"hidden-client": true}, nil
	}

	first, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to load hidden client map: %v", err)
	}
	first["mutated"] = true

	second, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to read cached hidden client map: %v", err)
	}
	if loads != 1 {
		t.Fatalf("expected loader to be called once within ttl, got %d", loads)
	}
	if second["mutated"] {
		t.Fatalf("expected cached map to be cloned before returning, got %#v", second)
	}

	current = base.Add(2 * time.Minute)
	third, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to refresh hidden client map: %v", err)
	}
	if !third["hidden-client"] {
		t.Fatalf("expected refreshed hidden map entry, got %#v", third)
	}
	if loads != 2 {
		t.Fatalf("expected cache refresh after ttl expiry, got %d loads", loads)
	}
}
