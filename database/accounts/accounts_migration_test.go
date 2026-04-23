package accounts

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

func TestCheckPasswordMigratesLegacyHash(t *testing.T) {
	db := dbcore.GetDBInstance()
	username := fmt.Sprintf("legacy-user-%d", time.Now().UnixNano())
	user := models.User{
		UUID:      uuid.NewString(),
		Username:  username,
		Passwd:    legacyHashPasswd("correctpassword"),
		CreatedAt: models.FromTime(time.Now()),
		UpdatedAt: models.FromTime(time.Now()),
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("failed to create legacy user: %v", err)
	}
	defer func() {
		_ = DeleteAccountByUsername(username)
	}()

	gotUUID, ok := CheckPassword(username, "correctpassword")
	if !ok {
		t.Fatal("expected legacy password to authenticate successfully")
	}
	if gotUUID != user.UUID {
		t.Fatalf("expected uuid %s, got %s", user.UUID, gotUUID)
	}

	var migrated models.User
	if err := db.Where("uuid = ?", user.UUID).First(&migrated).Error; err != nil {
		t.Fatalf("failed to reload migrated user: %v", err)
	}
	if migrated.Passwd == user.Passwd {
		t.Fatalf("expected password hash to be upgraded, still got legacy hash %q", migrated.Passwd)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(migrated.Passwd), []byte("correctpassword")); err != nil {
		t.Fatalf("expected migrated password to use bcrypt, got compare error: %v", err)
	}
}

func TestCreateAccountRejectsShortPassword(t *testing.T) {
	username := fmt.Sprintf("short-pass-user-%d", time.Now().UnixNano())
	_, err := CreateAccount(username, "short7")
	if err == nil {
		t.Fatal("expected short password to be rejected")
	}
	if !strings.Contains(err.Error(), "at least 8") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGetSessionMigratesLegacyPlaintextRecord(t *testing.T) {
	db := dbcore.GetDBInstance()
	username := fmt.Sprintf("session-user-%d", time.Now().UnixNano())
	legacySession := fmt.Sprintf("legacy-session-%d", time.Now().UnixNano())
	user, err := CreateAccount(username, "sessionpass")
	if err != nil {
		t.Fatalf("failed to create user: %v", err)
	}
	defer func() {
		_ = DeleteSession(legacySession)
		_ = DeleteAccountByUsername(username)
	}()

	record := models.Session{
		UUID:         user.UUID,
		Session:      legacySession,
		UserAgent:    "legacy-agent",
		Ip:           "127.0.0.1",
		LoginMethod:  "password",
		LatestOnline: models.FromTime(time.Now()),
		Expires:      models.FromTime(time.Now().Add(time.Hour)),
		CreatedAt:    models.FromTime(time.Now()),
	}
	if err := db.Create(&record).Error; err != nil {
		t.Fatalf("failed to create legacy session: %v", err)
	}

	gotUUID, err := GetSession(legacySession)
	if err != nil {
		t.Fatalf("expected legacy session lookup to succeed: %v", err)
	}
	if gotUUID != user.UUID {
		t.Fatalf("expected session to resolve to user %s, got %s", user.UUID, gotUUID)
	}

	hashedSession := SessionPublicID(legacySession)
	var migrated models.Session
	if err := db.Where("session = ?", hashedSession).First(&migrated).Error; err != nil {
		t.Fatalf("expected migrated hashed session to exist: %v", err)
	}
	if migrated.UUID != user.UUID {
		t.Fatalf("expected migrated session to keep uuid %s, got %s", user.UUID, migrated.UUID)
	}

	var legacyRecord models.Session
	err = db.Where("session = ?", legacySession).First(&legacyRecord).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected plaintext legacy session to be removed, got err=%v record=%#v", err, legacyRecord)
	}

	if err := DeleteSession(legacySession); err != nil {
		t.Fatalf("failed to delete migrated session: %v", err)
	}
	err = db.Where("session = ?", hashedSession).First(&models.Session{}).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected hashed session to be deleted, got %v", err)
	}
}
