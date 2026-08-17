package jsonRpc

import (
	"context"
	"testing"
	"time"
)

func TestResolveRecordQueryWindowClampsExplicitSpan(t *testing.T) {
	now := time.Date(2026, time.August, 7, 12, 0, 0, 0, time.UTC)
	requestedEnd := now.Add(-time.Hour)
	requestedStart := requestedEnd.Add(-30 * 24 * time.Hour)

	start, end, jerr := resolveRecordQueryWindow(
		now,
		0,
		requestedStart.Format(time.RFC3339),
		requestedEnd.Format(time.RFC3339),
	)
	if jerr != nil {
		t.Fatalf("unexpected validation error: %v", jerr)
	}
	if !end.Equal(requestedEnd) {
		t.Fatalf("expected end %v, got %v", requestedEnd, end)
	}
	wantStart := requestedEnd.Add(-time.Duration(maxHoursDefault) * time.Hour)
	if !start.Equal(wantStart) {
		t.Fatalf("expected explicit span to be clamped to %v, got %v", wantStart, start)
	}
}

func TestResolveRecordQueryWindowRejectsReversedRange(t *testing.T) {
	now := time.Date(2026, time.August, 7, 12, 0, 0, 0, time.UTC)
	_, _, jerr := resolveRecordQueryWindow(
		now,
		0,
		now.Format(time.RFC3339),
		now.Add(-time.Hour).Format(time.RFC3339),
	)
	if jerr == nil {
		t.Fatal("expected reversed time range to be rejected")
	}
}

func TestResolveRecordQueryWindowClampsGuestToTwentyFourHours(t *testing.T) {
	now := time.Date(2026, time.August, 17, 12, 0, 0, 0, time.UTC)
	requestedEnd := now.Add(-time.Hour)
	requestedStart := requestedEnd.Add(-7 * 24 * time.Hour)

	start, end, jerr := resolveRecordQueryWindowForPermission(
		now,
		maxHoursDefault,
		requestedStart.Format(time.RFC3339),
		requestedEnd.Format(time.RFC3339),
		"guest",
	)
	if jerr != nil {
		t.Fatalf("unexpected validation error: %v", jerr)
	}
	if !end.Equal(requestedEnd) {
		t.Fatalf("expected end %v, got %v", requestedEnd, end)
	}
	wantStart := requestedEnd.Add(-guestMaxHours * time.Hour)
	if !start.Equal(wantStart) {
		t.Fatalf("expected guest start to be clamped to %v, got %v", wantStart, start)
	}

	start, end, jerr = resolveRecordQueryWindowForPermission(now, maxHoursDefault, "", "", "guest")
	if jerr != nil {
		t.Fatalf("unexpected hours validation error: %v", jerr)
	}
	if got := end.Sub(start); got != guestMaxHours*time.Hour {
		t.Fatalf("expected guest hours window %v, got %v", guestMaxHours*time.Hour, got)
	}
}

func TestNormalizeRecordMaxCount(t *testing.T) {
	tests := []struct {
		input int
		want  int
	}{
		{input: -1, want: defaultMaxCount},
		{input: 0, want: defaultMaxCount},
		{input: 25, want: 25},
		{input: maxMaxCount + 1, want: maxMaxCount},
	}
	for _, test := range tests {
		if got := normalizeRecordMaxCount(test.input); got != test.want {
			t.Errorf("normalizeRecordMaxCount(%d) = %d, want %d", test.input, got, test.want)
		}
	}
}

func TestNormalizeRecordMaxCountCapsGuestAtDefault(t *testing.T) {
	if got := normalizeRecordMaxCountForPermission(maxMaxCount, "guest"); got != defaultMaxCount {
		t.Fatalf("guest maxCount = %d, want %d", got, defaultMaxCount)
	}
	if got := normalizeRecordMaxCountForPermission(maxMaxCount, "admin"); got != maxMaxCount {
		t.Fatalf("admin maxCount = %d, want %d", got, maxMaxCount)
	}
}

func TestHistoryQuerySlotsRejectWhenFull(t *testing.T) {
	slots := make(chan struct{}, 1)
	if !tryAcquireHistoryQuerySlot(context.Background(), slots) {
		t.Fatal("expected first history query to acquire the slot")
	}
	if tryAcquireHistoryQuerySlot(context.Background(), slots) {
		t.Fatal("expected full history query limiter to reject another query")
	}
	releaseHistoryQuerySlot(slots)
	if !tryAcquireHistoryQuerySlot(context.Background(), slots) {
		t.Fatal("expected released history query slot to be reusable")
	}
	releaseHistoryQuerySlot(slots)
}
