package accounts

import (
	"crypto/sha256"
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
	"github.com/wait/wait/utils/geoip"
	"github.com/wait/wait/utils/messageSender"
	"gorm.io/gorm"
)

const sessionHashPrefix = "sha256:"

var sessionMigrationOnce sync.Once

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
	if strings.HasPrefix(session, sessionHashPrefix) {
		return []string{session}
	}
	return []string{sessionStorageValue(session), session}
}

func migrateLegacySessions(db *gorm.DB) {
	sessionMigrationOnce.Do(func() {
		var sessions []models.Session
		if err := db.Find(&sessions).Error; err != nil {
			return
		}
		for _, sessionRecord := range sessions {
			if sessionRecord.Session == "" || strings.HasPrefix(sessionRecord.Session, sessionHashPrefix) {
				continue
			}
			_ = db.Model(&models.Session{}).Where("session = ?", sessionRecord.Session).Update("session", sessionStorageValue(sessionRecord.Session)).Error
		}
	})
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

// GetAllSessions 获取所有会话
func GetAllSessions() (sessions []models.Session, err error) {
	db := dbcore.GetDBInstance()
	migrateLegacySessions(db)
	err = db.Find(&sessions).Error
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

// CreateSession 创建新会话
func CreateSession(uuid string, expires int, userAgent, ip, login_method string) (string, error) {
	db := dbcore.GetDBInstance()
	session := utils.GenerateRandomString(32)
	storedSession := sessionStorageValue(session)

	sessionRecord := models.Session{
		UUID:         uuid,
		Session:      storedSession,
		Expires:      models.FromTime(time.Now().Add(time.Duration(expires) * time.Second)),
		UserAgent:    userAgent,
		Ip:           ip,
		LoginMethod:  login_method,
		LatestOnline: models.FromTime(time.Now()),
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

func GetUserBySession(session string) (models.User, error) {
	db := dbcore.GetDBInstance()
	sessionRecord, err := lookupSessionRecord(db, session)
	if err != nil {
		return models.User{}, err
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
	return nil
}

func DeleteAllSessions() error {
	db := dbcore.GetDBInstance()
	result := db.Where("1 = 1").Delete(&models.Session{})
	if result.Error != nil {
		return result.Error
	}
	return nil
}

// DeleteExpiredSessions 删除所有已过期的 session。
// 历史上过期 session 只在被访问时（GetSession）才删，长期运行的实例 sessions 表
// 会持续堆积（review-P1 #12）。由 cmd/scheduled.go 的重清理循环定期调用。
// 用 expires < now 而非 latest_online，与 GetSession 的过期判断语义一致。
func DeleteExpiredSessions() error {
	db := dbcore.GetDBInstance()
	return db.Where("expires < ?", time.Now()).Delete(&models.Session{}).Error
}

func UpdateLatestOnline(session string) error {
	db := dbcore.GetDBInstance()
	return db.Model(&models.Session{}).Where("session = ?", SessionPublicID(session)).Update("latest_online", time.Now()).Error
}

func UpdateLatestUserAgent(session, userAgent string) error {
	db := dbcore.GetDBInstance()
	return db.Model(&models.Session{}).Where("session = ?", SessionPublicID(session)).Update("latest_user_agent", userAgent).Error
}
func UpdateLatestIp(session, ip string) error {
	db := dbcore.GetDBInstance()
	return db.Model(&models.Session{}).Where("session = ?", SessionPublicID(session)).Update("latest_ip", ip).Error
}

func UpdateLatest(session, useragent, ip string) error {
	db := dbcore.GetDBInstance()
	return db.Model(&models.Session{}).Where("session = ?", SessionPublicID(session)).Updates(map[string]interface{}{
		"latest_online":     time.Now(),
		"latest_user_agent": useragent,
		"latest_ip":         ip,
	}).Error
}
