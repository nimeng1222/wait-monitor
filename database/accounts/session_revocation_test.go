package accounts

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/connectionregistry"
)

func TestDeleteSessionRevokesLiveConnections(t *testing.T) {
	rawSession := "live-session-" + uuid.NewString()
	storedSession := SessionPublicID(rawSession)
	db := dbcore.GetDBInstance()
	if err := db.Create(&models.Session{
		UUID:    uuid.NewString(),
		Session: storedSession,
		Expires: models.FromTime(time.Now().Add(time.Hour)),
	}).Error; err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { _ = db.Delete(&models.Session{}, "session = ?", storedSession).Error })

	var revoked atomic.Int32
	release := connectionregistry.RegisterAdmin(storedSession, "", func() { revoked.Add(1) })
	defer release()
	if err := DeleteSession(rawSession); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if got := revoked.Load(); got != 1 {
		t.Fatalf("revoke callback calls = %d, want 1", got)
	}
}
