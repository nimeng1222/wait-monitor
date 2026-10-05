package clients

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func createTestClientRecord(t *testing.T, client models.Client) {
	t.Helper()

	db := dbcore.GetDBInstance()
	if client.UUID == "" {
		client.UUID = uuid.NewString()
	}
	if client.Token == "" {
		client.Token = fmt.Sprintf("token-%s", client.UUID)
	}
	if client.Name == "" {
		client.Name = "billing-test-node"
	}
	if client.CreatedAt.ToTime().IsZero() {
		client.CreatedAt = models.FromTime(time.Now())
	}
	if client.UpdatedAt.ToTime().IsZero() {
		client.UpdatedAt = models.FromTime(time.Now())
	}

	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("failed to create test client: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Delete(&models.Client{}, "uuid = ?", client.UUID).Error
	})
}

func TestSaveClientDerivesExpiryFromPurchaseDateAndCycle(t *testing.T) {
	db := dbcore.GetDBInstance()
	loc := models.GetAppLocation()
	purchaseDate := time.Date(2026, time.April, 18, 0, 0, 0, 0, loc)
	expectedExpiry, ok := CalculateExpiryTime(purchaseDate, 30)
	if !ok {
		t.Fatal("expected monthly billing cycle to derive an expiry")
	}

	clientUUID := uuid.NewString()
	createTestClientRecord(t, models.Client{
		UUID:         clientUUID,
		Token:        fmt.Sprintf("token-%s", clientUUID),
		BillingCycle: 30,
	})

	if err := SaveClient(map[string]interface{}{
		"uuid":          clientUUID,
		"purchase_date": "2026-04-18",
	}); err != nil {
		t.Fatalf("failed to save purchase_date: %v", err)
	}

	var stored models.Client
	if err := db.Where("uuid = ?", clientUUID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload client: %v", err)
	}
	if !stored.PurchaseDate.ToTime().Equal(purchaseDate) {
		t.Fatalf("expected purchase_date %s, got %s", purchaseDate, stored.PurchaseDate.ToTime())
	}
	if !stored.ExpiredAt.ToTime().Equal(expectedExpiry) {
		t.Fatalf("expected derived expiry %s, got %s", expectedExpiry, stored.ExpiredAt.ToTime())
	}
}

func TestSaveClientRecalculatesExpiryWhenBillingCycleChanges(t *testing.T) {
	db := dbcore.GetDBInstance()
	loc := models.GetAppLocation()
	purchaseDate := time.Date(2026, time.April, 18, 0, 0, 0, 0, loc)
	initialExpiry, _ := CalculateExpiryTime(purchaseDate, 30)
	expectedExpiry, _ := CalculateExpiryTime(purchaseDate, 90)

	clientUUID := uuid.NewString()
	createTestClientRecord(t, models.Client{
		UUID:         clientUUID,
		Token:        fmt.Sprintf("token-%s", clientUUID),
		BillingCycle: 30,
		PurchaseDate: models.FromTime(purchaseDate),
		ExpiredAt:    models.FromTime(initialExpiry),
	})

	if err := SaveClient(map[string]interface{}{
		"uuid":          clientUUID,
		"billing_cycle": float64(90),
	}); err != nil {
		t.Fatalf("failed to save billing_cycle: %v", err)
	}

	var stored models.Client
	if err := db.Where("uuid = ?", clientUUID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload client: %v", err)
	}
	if stored.BillingCycle != 90 {
		t.Fatalf("expected billing_cycle 90, got %d", stored.BillingCycle)
	}
	if !stored.ExpiredAt.ToTime().Equal(expectedExpiry) {
		t.Fatalf("expected recalculated expiry %s, got %s", expectedExpiry, stored.ExpiredAt.ToTime())
	}
}

func TestSaveClientValidatesTrafficResetType(t *testing.T) {
	clientUUID := uuid.NewString()
	createTestClientRecord(t, models.Client{
		UUID:  clientUUID,
		Token: fmt.Sprintf("token-%s", clientUUID),
	})

	if err := SaveClient(map[string]interface{}{
		"uuid":               clientUUID,
		"traffic_reset_type": "weekly",
	}); err == nil {
		t.Fatal("expected invalid traffic_reset_type to fail")
	}

	if err := SaveClient(map[string]interface{}{
		"uuid":               clientUUID,
		"traffic_reset_type": "purchase_day",
	}); err != nil {
		t.Fatalf("expected valid traffic_reset_type to save: %v", err)
	}

	var stored models.Client
	if err := dbcore.GetDBInstance().Where("uuid = ?", clientUUID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload client: %v", err)
	}
	if stored.TrafficResetType != "purchase_day" {
		t.Fatalf("expected purchase_day, got %q", stored.TrafficResetType)
	}
}
