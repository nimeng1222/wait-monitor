package renewal

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	clientstore "github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/ws"
)

func TestCheckAndAutoRenewalUpdatesPurchaseDateAndExpiry(t *testing.T) {
	db := dbcore.GetDBInstance()
	loc := models.GetAppLocation()
	clientUUID := uuid.NewString()
	expiredAt := time.Now().In(loc).Truncate(time.Second).Add(-24 * time.Hour)
	expectedExpiry, ok := clientstore.CalculateExpiryTime(expiredAt, 30)
	if !ok {
		t.Fatal("expected monthly billing cycle to derive an expiry")
	}

	client := models.Client{
		UUID:         clientUUID,
		Token:        fmt.Sprintf("token-%s", clientUUID),
		Name:         "renewal-test-node",
		BillingCycle: 30,
		AutoRenewal:  true,
		ExpiredAt:    models.FromTime(expiredAt),
		CreatedAt:    models.FromTime(time.Now()),
		UpdatedAt:    models.FromTime(time.Now()),
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("failed to create test client: %v", err)
	}
	defer func() {
		ws.DeleteConnectedClients(clientUUID)
		_ = db.Delete(&models.Client{}, "uuid = ?", clientUUID).Error
	}()

	ws.SetConnectedClients(clientUUID, &ws.SafeConn{})

	CheckAndAutoRenewal(client)

	var stored models.Client
	if err := db.Where("uuid = ?", clientUUID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload renewed client: %v", err)
	}
	if !stored.PurchaseDate.ToTime().Equal(expiredAt) {
		t.Fatalf("expected purchase_date %s, got %s", expiredAt, stored.PurchaseDate.ToTime())
	}
	if !stored.ExpiredAt.ToTime().Equal(expectedExpiry) {
		t.Fatalf("expected renewed expiry %s, got %s", expectedExpiry, stored.ExpiredAt.ToTime())
	}
}
