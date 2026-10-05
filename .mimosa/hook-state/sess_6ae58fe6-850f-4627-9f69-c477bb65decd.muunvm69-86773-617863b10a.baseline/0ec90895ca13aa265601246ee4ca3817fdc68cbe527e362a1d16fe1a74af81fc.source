package synthetic

import "testing"

// review-2026-09-20 performance: bound concurrent probes, including manual runs.
func TestProbeAdmissionBoundsConcurrencyAndExcludesSameCheck(t *testing.T) {
	release, ok := acquireProbe(900001)
	if !ok {
		t.Fatal("first probe rejected")
	}
	if duplicate, ok := acquireProbe(900001); ok {
		duplicate()
		t.Fatal("duplicate probe admitted")
	}
	releases := []func(){release}
	for i := 1; i < cap(probeSlots); i++ {
		next, ok := acquireProbe(uint(900001 + i))
		if !ok {
			t.Fatal("probe rejected before capacity")
		}
		releases = append(releases, next)
	}
	if excess, ok := acquireProbe(999999); ok {
		excess()
		t.Error("capacity exceeded")
	}
	for _, done := range releases {
		done()
	}
	next, ok := acquireProbe(900001)
	if !ok {
		t.Fatal("completed probe did not release admission")
	}
	next()
}
