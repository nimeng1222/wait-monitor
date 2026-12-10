package api

import (
	"testing"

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

// review-2026-12-10: getHiddenClientUUIDMapCached delegates directly to the shared
// database/clients cache (no stale local 30s cache) and returns a safe clone.
func TestGetHiddenClientUUIDMapCachedClonesAndReflectsUpdatesImmediately(t *testing.T) {
	originalLoader := hiddenClientMapLoader
	t.Cleanup(func() {
		hiddenClientMapLoader = originalLoader
	})

	current := map[string]bool{"hidden-client": true}
	hiddenClientMapLoader = func() (map[string]bool, error) {
		return current, nil
	}

	first, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to load hidden client map: %v", err)
	}
	first["mutated"] = true

	second, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to read hidden client map: %v", err)
	}
	if second["mutated"] {
		t.Fatalf("expected hidden client map to be cloned before returning, got %#v", second)
	}

	// Changing the underlying cached set takes effect immediately (no stale 30s local TTL).
	current = map[string]bool{"hidden-client-2": true}
	third, err := getHiddenClientUUIDMapCached()
	if err != nil {
		t.Fatalf("failed to refresh hidden client map: %v", err)
	}
	if third["hidden-client"] || !third["hidden-client-2"] {
		t.Fatalf("expected immediate reflection of underlying cache update, got %#v", third)
	}
}

// review-2026-12-10 M-M8: guest WS quota saturation must not starve admin WS slots.
func TestAdminWSQuotaPoolIsIsolatedFromGuestPool(t *testing.T) {
	if publicClientsWSQuota == adminClientsWSQuota {
		t.Fatal("expected admin WS quota pool to be separate from public WS quota pool")
	}
	guestLease, ok := publicClientsWSQuota.Acquire("198.51.100.1")
	if !ok {
		t.Fatal("expected guest acquire to succeed")
	}
	defer guestLease.Release()
	adminLease, ok := adminClientsWSQuota.Acquire("198.51.100.1")
	if !ok {
		t.Fatal("expected admin acquire to succeed independently")
	}
	adminLease.Release()
}
