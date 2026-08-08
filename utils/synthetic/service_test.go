package synthetic

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

func TestNormalizeAndValidateRejectsUnsafeOrInvalidConfiguration(t *testing.T) {
	cases := []models.SyntheticCheck{
		{Name: "bad", Type: "http", Target: "file:///etc/passwd", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
		{Name: "bad", Type: "tcp", Target: "example.com", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
		{Name: "bad", Type: "dns", Target: "https://example.com", IntervalSeconds: 60, TimeoutSeconds: 10, FailureThreshold: 1, RecoveryThreshold: 1},
	}
	for _, check := range cases {
		check := check
		if err := NormalizeAndValidate(&check); err == nil {
			t.Fatalf("expected invalid check to fail: %#v", check)
		}
	}
}

func TestProbesRejectLoopbackTargets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := probeTCP(ctx, "127.0.0.1:80"); err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("TCP loopback error = %v", err)
	}
	check := models.SyntheticCheck{Type: "http", Target: "http://127.0.0.1/", Method: "GET", ExpectedStatus: 200, TimeoutSeconds: 1}
	if err := probeHTTP(ctx, check); err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("HTTP loopback error = %v", err)
	}
}
