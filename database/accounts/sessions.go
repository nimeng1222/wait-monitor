package accounts

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	messageevent "github.com/wait/wait/database/models/messageEvent"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/geoip"
	"github.com/wait/wait/utils/messageSender"
	"gorm.io/gorm"
)

const (
	sessionHashPrefix       = "sha256:"
	sessionManagementPrefix = "sid:"
)

var (
	// review-2026-11-30 P2-6: track legacy session migration with a mutex + bool
	// instead of sync.Once so transient DB errors on startup can be retried.
	sessionMigrationMu   sync.Mutex
	sessionMigrationDone bool
)

func sessionStorageValue(session string) string {
	if session == "" {
		return ""
	}
	if strings.HasPrefix(session, sessionHashPrefix) {
		return session
	}
	sum := sha256.Sum256([]byte(session))
	return sessionHashPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

func sessionLookupCandidates(session string) []string {
	if session == "" {
		return nil
	}
	// A stored verifier is not a browser credential. Accepting it here would
	// turn a database read into an immediately replayable admin session.
	// review-2026-08-17 P1-8
	if strings.HasPrefix(session, sessionHashPrefix) {
		return nil
	}
	return []string{sessionStorageValue(session), session}
}

func sessionManagementIDFromStored(storedSession string) string {
	if storedSession == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("wait-session-management-v1\x00" + storedSession))
	return sessionManagementPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

func migrateLegacySessions(db *gorm.DB) {
	sessionMigrationMu.Lock()
	defer sessionMigrationMu.Unlock()
	if sessionMigrationDone {
		return
	}
	var sessions []models.Session
	if err := db.Find(&sessions).Error; err != nil {
		return
	}
	allMigrated := true
	for _, sessionRecord := range sessions {
		if sessionRecord.Session == "" || strings.HasPrefix(sessionRecord.Session, sessionHashPrefix) {
			continue
		}
		if err := db.Model(&models.Session{}).Where("session = ?", sessionRecord.Session).Update("session", sessionStorageValue(sessionRecord.Session)).Error; err != nil {
			allMigrated = false
		}
	}
	if allMigrated {
		sessionMigrationDone = true
	}
}

func lookupSessionRecord(db *gorm.DB, session string) (models.Session, error) {
	migrateLegacySessions(db)
	for _, candidate := range sessionLookupCandidates(session) {
		var sessionRecord models.Session
		err := db.Where("session = ?", candidate).First(&sessionRecord).Error
		if err == nil {
			return sessionRecord, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Session{}, err
		}
	}
	return models.Session{}, gorm.ErrRecordNotFound
}

func migrateLegacySessionRecord(db *gorm.DB, session string, sessionRecord *models.Session) {
	if session == "" || sessionRecord == nil {
		return
	}
	if strings.HasPrefix(sessionRecord.Session, sessionHashPrefix) || sessionRecord.Session != session {
		return
	}
	hashedSession := sessionStorageValue(session)
	if err := db.Model(&models.Session{}).Where("session = ?", session).Update("session", hashedSession).Error; err == nil {
		sessionRecord.Session = hashedSession
	}
}

// SessionPublicID 返回会话在数据库中的稳定标识。
func SessionPublicID(session string) string {
	return sessionStorageValue(session)
}

// SessionManagementID returns the non-authenticating identifier exposed by the
// session management API. It is intentionally distinct from the DB verifier.
func SessionManagementID(session string) string {
	if session == "" {
		return ""
	}
	return sessionManagementIDFromStored(sessionStorageValue(session))
}

// GetAllSessions 获取所有会话
func GetAllSessions() (sessions []models.Session, err error) {
	db := dbcore.GetDBInstance()
	migrateLegacySessions(db)
	err = db.Find(&sessions).Error
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		sessions[i].Session = sessionManagementIDFromStored(sessions[i].Session)
	}
	return sessions, nil
}

// CreateSession 创建新会话
func CreateSession(uuid string, expires int, userAgent, ip, login_method string) (string, error) {
	db := dbcore.GetDBInstance()
	session := utils.GenerateRandomString(32)
	storedSession := sessionStorageValue(session)

	now := time.Now()
	sessionRecord := models.Session{
		UUID:         uuid,
		Session:      storedSession,
		Expires:      models.FromTime(now.Add(time.Duration(expires) * time.Second)),
		UserAgent:    userAgent,
		Ip:           ip,
		LoginMethod:  login_method,
		LatestOnline: models.FromTime(now),
		CreatedAt:    models.Now(),
	}
	go func() {
		LoginNotification, _ := config.GetAs[bool](config.LoginNotificationKey, false)
		if LoginNotification {
			ipAddr := net.ParseIP(ip)
			ipinfo, _ := geoip.GetGeoInfo(ipAddr)
			loc := "unknown"
			if ipinfo != nil && ipinfo.Name != "" {
				loc = ipinfo.Name
			}
			messageSender.SendEvent(models.EventMessage{
				Event:   messageevent.Login,
				Time:    time.Now(),
				Message: fmt.Sprintf("%s: %s (%s)\n%s", login_method, ip, loc, userAgent),
				Emoji:   "🔑",
				Source:  models.NotificationRouteSourceSession,
			})
		}
	}()

	err := db.Create(&sessionRecord).Error
	if err != nil {
		return "", err
	}
	return session, nil
}

// GetSession 根据会话 ID 获取 UUID
func GetSession(session string) (uuid string, err error) {
	db := dbcore.GetDBInstance()
	sessionRecord, err := lookupSessionRecord(db, session)
	if err != nil {
		return "", err
	}

	if time.Now().After(sessionRecord.Expires.ToTime()) {
		// 会话已过期，删除它
		_ = DeleteSession(session)
		return "", errors.New("session expired")
	}

	migrateLegacySessionRecord(db, session, &sessionRecord)
	return sessionRecord.UUID, nil
}

// SessionExpiry supplies an absolute lifetime for long-lived transports.
// review-2026-09-20 R05: activity must not extend authentication expiry.
func SessionExpiry(session string) (time.Time, error) {
	record, err := lookupSessionRecord(dbcore.GetDBInstance(), session)
	return record.Expires.ToTime(), err
}

func GetUserBySession(session string) (models.User, error) {
	db := dbcore.GetDBInstance()
	sessionRecord, err := lookupSessionRecord(db, session)
	if err != nil {
		return models.User{}, err
	}
	// review-2026-11-30 P2-6: enforce session expiration consistently with GetSession.
	if time.Now().After(sessionRecord.Expires.ToTime()) {
		_ = DeleteSession(session)
		return models.User{}, errors.New("session expired")
	}
	migrateLegacySessionRecord(db, session, &sessionRecord)
	return GetUserByUUID(sessionRecord.UUID)
}

// DeleteSession 删除指定会话
func DeleteSession(session string) (err error) {
	db := dbcore.GetDBInstance()
	migrateLegacySessions(db)
	for _, candidate := range sessionLookupCandidates(session) {
		result := db.Where("session = ?", candidate).Delete(&models.Session{})
		if result.Error != nil {
			return result.Error
		}
	}
	connectionregistry.RevokeAdminSession(SessionPublicID(session))
	return nil
}

// DeleteSessionByManagementID revokes a session using the identifier returned
// by GetAllSessions. The stored verifier is never accepted by this API.
func DeleteSessionByManagementID(managementID string) error {
	if !strings.HasPrefix(managementID, sessionManagementPrefix) {
		return nil
	}

	db := dbcore.GetDBInstance()
	migrateLegacySessions(db)
	var sessions []models.Session
	if err := db.Find(&sessions).Error; err != nil {
		return err
	}
	for _, sessionRecord := range sessions {
		candidate := sessionManagementIDFromStored(sessionRecord.Session)
		if len(candidate) != len(managementID) || subtle.ConstantTimeCompare([]byte(candidate), []byte(managementID)) != 1 {
			continue
		}
		if err := db.Where("session = ?", sessionRecord.Session).Delete(&models.Session{}).Error; err != nil {
			return err
		}
		connectionregistry.RevokeAdminSession(sessionRecord.Session)
		return nil
	}
	return nil
}

func DeleteAllSessions() error {
	db := dbcore.GetDBInstance()
	result := db.Where("1 = 1").Delete(&models.Session{})
	if result.Error != nil {
		return result.Error
	}
	connectionregistry.RevokeAllAdmins()
	return nil
}

// DeleteSessionsByUUID 删除指定用户的所有会话（review-fix S-M5）。
// 用于改密后仅失效目标用户自己的会话，避免像 DeleteAllSessions 那样误伤其他管理员。
func DeleteSessionsByUUID(uuid string) error {
	db := dbcore.GetDBInstance()
	if err := db.Where("uuid = ?", uuid).Delete(&models.Session{}).Error; err != nil {
		return err
	}
	connectionregistry.RevokeAdminUser(uuid)
	return nil
}

// DeleteExpiredSessions 删除所有已过期的 session。
// 历史上过期 session 只在被访问时（GetSession）才删，长期运行的实例 sessions 表
// 会持续堆积（review-P1 #12）。由 cmd/scheduled.go 的重清理循环定期调用。
// 用 expires < now 而非 latest_online，与 GetSession 的过期判断语义一致。
func DeleteExpiredSessions() error {
	db := dbcore.GetDBInstance()
	var expired []models.Session
	// review-2026-12-10: bind LocalTime so SQLite text comparison matches stored format/timezone.
	now := models.FromTime(time.Now())
	if err := db.Where("expires <= ?", now).Find(&expired).Error; err != nil {
		return err
	}
	if err := db.Where("expires <= ?", now).Delete(&models.Session{}).Error; err != nil {
		return err
	}
	for _, session := range expired {
		connectionregistry.RevokeAdminSession(session.Session)
	}
	return nil
}
