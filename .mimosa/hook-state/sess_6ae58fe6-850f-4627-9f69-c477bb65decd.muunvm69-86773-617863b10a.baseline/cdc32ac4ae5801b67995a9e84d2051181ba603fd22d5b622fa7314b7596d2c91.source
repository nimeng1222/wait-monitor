package monitoring

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wait/wait/database/models"
)

// review-2026-09-24 P3: a cert_expiring incident must read as a certificate
// problem instead of a generic outage, including when the incident is refreshed
// by later failures and when the title reaches the notification payload.
func TestRecordResultCertExpiringIncidentTitleMentionsCertificate(t *testing.T) {
	db := setupMonitoringTestDB(t)
	check := testCheck()
	check.Type = "tls"
	check.Target = "example.com:443"
	check.FailureThreshold = 1
	check.RecoveryThreshold = 1
	if err := CreateCheck(&check); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	notification, err := RecordResult(check.Id, models.SyntheticResult{
		Success: false,
		Status:  "cert_expiring",
		Message: "certificate expires at " + now.Add(5*24*time.Hour).Format(time.RFC3339),
	}, now)
	if err != nil {
		t.Fatalf("RecordResult error = %v", err)
	}

	var incident models.Incident
	if err := db.Where("fingerprint = ?", "synthetic:"+uintString(check.Id)).First(&incident).Error; err != nil {
		t.Fatalf("an expiring certificate must open an incident: %v", err)
	}
	wanted := check.Name + " certificate expiring"
	if incident.Title != wanted {
		t.Fatalf("incident title = %q, want %q", incident.Title, wanted)
	}
	if strings.Contains(incident.Title, "unavailable") {
		t.Fatalf("incident title %q still reads as an outage", incident.Title)
	}
	if notification == nil {
		t.Fatal("expected a threshold notification")
	}
	if notification.Title != wanted {
		t.Fatalf("notification title = %q, want %q", notification.Title, wanted)
	}

	// A later failure on the open incident refreshes the title and must not
	// regress it to the outage wording.
	if _, err := RecordResult(check.Id, models.SyntheticResult{
		Success: false,
		Status:  "cert_expiring",
		Message: "certificate expires at " + now.Add(4*24*time.Hour).Format(time.RFC3339),
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordResult refresh error = %v", err)
	}
	if err := db.First(&incident, incident.Id).Error; err != nil {
		t.Fatal(err)
	}
	if incident.Title != wanted {
		t.Fatalf("refreshed incident title = %q, want %q", incident.Title, wanted)
	}
}

// review-2026-09-24 P3: every other failure status keeps the established
// "<name> unavailable" title format.
func TestRecordResultFailureIncidentTitleKeepsUnavailableWording(t *testing.T) {
	db := setupMonitoringTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	statuses := []string{"service_error", "", "timeout", "auth_error", "rate_limited", "network_error", "model_unavailable", "invalid_response"}
	for i, status := range statuses {
		check := testCheck()
		check.Name = fmt.Sprintf("checkout-%s", status)
		if check.Name == "checkout-" {
			check.Name = "checkout-empty-status"
		}
		check.FailureThreshold = 1
		check.RecoveryThreshold = 1
		if err := CreateCheck(&check); err != nil {
			t.Fatal(err)
		}
		if _, err := RecordResult(check.Id, models.SyntheticResult{
			Success: false,
			Status:  status,
			Message: "boom",
		}, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("RecordResult(%q) error = %v", status, err)
		}
		var incident models.Incident
		if err := db.Where("fingerprint = ?", "synthetic:"+uintString(check.Id)).First(&incident).Error; err != nil {
			t.Fatalf("status %q: expected an incident: %v", status, err)
		}
		wanted := check.Name + " unavailable"
		if incident.Title != wanted {
			t.Fatalf("status %q: incident title = %q, want %q", status, incident.Title, wanted)
		}
	}
}
