package accounts

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestUnbindExternalAccountSafelyProtectsLastBinding(t *testing.T) {
	db := dbcore.GetDBInstance()
	target := models.User{
		UUID:     uuid.NewString(),
		Username: "sso-target-" + uuid.NewString(),
		Passwd:   "not-used-in-this-test",
		SSOID:    "external-target",
	}
	if err := db.Create(&target).Error; err != nil {
		t.Fatalf("create target user: %v", err)
	}
	t.Cleanup(func() { _ = db.Delete(&models.User{}, "uuid = ?", target.UUID).Error })

	var existingBound int64
	if err := db.Model(&models.User{}).Where("uuid <> ? AND TRIM(sso_id) <> ''", target.UUID).Count(&existingBound).Error; err != nil {
		t.Fatalf("count existing bindings: %v", err)
	}
	if existingBound != 0 {
		t.Skip("shared test database already contains another SSO binding")
	}
	if err := unbindExternalAccountWithState(target.UUID, true); !errors.Is(err, ErrLastSSOBinding) {
		t.Fatalf("last binding error = %v", err)
	}

	other := models.User{
		UUID:     uuid.NewString(),
		Username: "sso-other-" + uuid.NewString(),
		Passwd:   "not-used-in-this-test",
		SSOID:    "external-other",
	}
	if err := db.Create(&other).Error; err != nil {
		t.Fatalf("create other user: %v", err)
	}
	t.Cleanup(func() { _ = db.Delete(&models.User{}, "uuid = ?", other.UUID).Error })
	if err := unbindExternalAccountWithState(target.UUID, true); err != nil {
		t.Fatalf("unbind with another login path: %v", err)
	}
	var reloaded models.User
	if err := db.First(&reloaded, "uuid = ?", target.UUID).Error; err != nil {
		t.Fatalf("reload target user: %v", err)
	}
	if reloaded.SSOID != "" {
		t.Fatalf("SSO binding was not cleared: %q", reloaded.SSOID)
	}
}
