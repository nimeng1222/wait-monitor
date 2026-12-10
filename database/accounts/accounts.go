package accounts

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils"
	logutil "github.com/wait/wait/utils/log"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	ErrLastSSOBinding = fmt.Errorf("cannot remove the last SSO binding while password login is disabled")
	loginMethodMu     sync.Mutex

	// review-2026-12-10: raise bcrypt cost for newly hashed passwords from 10 to 12.
	// Package-level var allows targeted unit tests to override if needed.
	bcryptCost = 12

	// review-2026-11-30 N21: dummy bcrypt hash evaluated when a username does not
	// exist so CheckPassword consumes comparable CPU time and prevents username
	// enumeration via response timing.
	dummyBcryptHashOnce sync.Once
	dummyBcryptHash     []byte
)

func getDummyBcryptHash() []byte {
	dummyBcryptHashOnce.Do(func() {
		hash, err := bcrypt.GenerateFromPassword([]byte("wait-dummy-timing-equalizer"), bcryptCost)
		if err == nil {
			dummyBcryptHash = hash
		}
	})
	return dummyBcryptHash
}

func AcquireLoginMethodChangeLock() func() {
	loginMethodMu.Lock()
	var once sync.Once
	return func() { once.Do(loginMethodMu.Unlock) }
}

const (
	legacyPasswordSalt = "06Wm4Jv1Hkxx"
	MinPasswordLength  = 8
)

// normalizeUsername 将用户名统一转换为小写并去除首尾空白，
// 确保登录、创建、重置等操作对大小写不敏感。
func normalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// CheckPassword 检查密码是否正确（用户名大小写不敏感）
//
// 如果密码正确，返回用户的 UUID 和 true；否则返回空字符串和 false
func CheckPassword(username, passwd string) (uuid string, success bool) {
	db := dbcore.GetDBInstance()
	var user models.User
	result := db.Where("LOWER(username) = LOWER(?)", username).First(&user)
	if result.Error != nil {
		// review-2026-11-30 N21: perform a dummy bcrypt comparison on unknown usernames
		// to equalize password-check latency and prevent timing-based user enumeration.
		if dummy := getDummyBcryptHash(); len(dummy) > 0 {
			_ = bcrypt.CompareHashAndPassword(dummy, []byte(passwd))
		}
		// 静默处理错误，不显示日志
		return "", false
	}
	if strings.HasPrefix(user.Passwd, "$2") {
		if err := bcrypt.CompareHashAndPassword([]byte(user.Passwd), []byte(passwd)); err == nil {
			return user.UUID, true
		}
		return "", false
	}

	// review-2026-12-10: legacy static-salt SHA-256 verification path.
	// Equalize timing on failure with a dummy bcrypt compare, and upgrade
	// verified legacy passwords directly with bcrypt (including short legacy
	// passwords < MinPasswordLength so they are not stuck on SHA-256).
	if subtle.ConstantTimeCompare([]byte(legacyHashPasswd(passwd)), []byte(user.Passwd)) != 1 {
		if dummy := getDummyBcryptHash(); len(dummy) > 0 {
			_ = bcrypt.CompareHashAndPassword(dummy, []byte(passwd))
		}
		return "", false
	}
	if len(passwd) > 72 {
		logutil.Warn("AUTH", "legacy password exceeds bcrypt 72-byte limit; refusing login until password reset",
			slog.String("user_uuid", user.UUID),
		)
		return "", false
	}
	upgradedHash, err := bcrypt.GenerateFromPassword([]byte(passwd), bcryptCost)
	if err != nil {
		logutil.Warn("AUTH", "failed to upgrade legacy password hash to bcrypt",
			slog.String("user_uuid", user.UUID),
			slog.String("error", err.Error()),
		)
		return "", false
	}
	if err := db.Model(&models.User{}).Where("uuid = ?", user.UUID).Updates(map[string]interface{}{
		"passwd":     string(upgradedHash),
		"updated_at": models.FromTime(time.Now()),
	}).Error; err != nil {
		return "", false
	}
	return user.UUID, true
}

// ForceResetPassword 强制重置用户密码并撤销该用户所有现有会话。review-2026-12-10
func ForceResetPassword(username, passwd string) (err error) {
	db := dbcore.GetDBInstance()
	hashedPassword, err := hashPasswd(passwd)
	if err != nil {
		return err
	}
	var user models.User
	if err := db.Where("LOWER(username) = LOWER(?)", username).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("user not found")
		}
		return err
	}
	result := db.Model(&models.User{}).Where("uuid = ?", user.UUID).Updates(map[string]interface{}{
		"passwd":     hashedPassword,
		"updated_at": models.FromTime(time.Now()),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("user not found")
	}
	return DeleteSessionsByUUID(user.UUID)
}

// legacyHashPasswd 保留旧版固定盐 SHA-256 逻辑，用于平滑迁移已存在账号。
func legacyHashPasswd(passwd string) string {
	saltedPassword := passwd + legacyPasswordSalt
	hash := sha256.New()
	hash.Write([]byte(saltedPassword))
	hashedPassword := base64.StdEncoding.EncodeToString(hash.Sum(nil))
	return hashedPassword
}

// hashPasswd 使用 bcrypt 生成新密码哈希。
func hashPasswd(passwd string) (string, error) {
	if len(passwd) < MinPasswordLength {
		return "", fmt.Errorf("password must be at least %d characters long", MinPasswordLength)
	}
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(passwd), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(hashedPassword), nil
}

func CreateAccount(username, passwd string) (user models.User, err error) {
	db := dbcore.GetDBInstance()
	hashedPassword, err := hashPasswd(passwd)
	if err != nil {
		return models.User{}, err
	}
	now := models.Now()
	user = models.User{
		UUID:      uuid.New().String(),
		Username:  normalizeUsername(username),
		Passwd:    hashedPassword,
		CreatedAt: now,
		UpdatedAt: now,
	}
	err = db.Create(&user).Error
	if err != nil {
		return models.User{}, err
	}
	return user, nil
}

func DeleteAccountByUsername(username string) (err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("LOWER(username) = LOWER(?)", username).Delete(&models.User{}).Error
	if err != nil {
		return err
	}
	return nil
}

// 创建默认管理员账户，使用环境变量 ADMIN_USERNAME 作为用户名，环境变量 ADMIN_PASSWORD 作为密码
func CreateDefaultAdminAccount() (username, passwd string, err error) {
	db := dbcore.GetDBInstance()

	username = normalizeUsername(os.Getenv("ADMIN_USERNAME"))
	if username == "" {
		username = "admin"
	}

	passwd = os.Getenv("ADMIN_PASSWORD")
	if passwd == "" {
		passwd = utils.GeneratePassword()
	}

	hashedPassword, err := hashPasswd(passwd)
	if err != nil {
		return "", "", err
	}

	user := models.User{
		UUID:      uuid.New().String(),
		Username:  username,
		Passwd:    hashedPassword,
		SSOID:     "",
		CreatedAt: models.FromTime(time.Now()),
		UpdatedAt: models.FromTime(time.Now()),
	}

	err = db.Create(&user).Error
	if err != nil {
		return "", "", err
	}

	return username, passwd, nil
}

func GetUserByUUID(uuid string) (user models.User, err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("uuid = ?", uuid).First(&user).Error
	if err != nil {
		return models.User{}, err
	}
	return user, nil
}

// 通过 SSO 信息获取用户
func GetUserBySSO(ssoID string) (user models.User, err error) {
	db := dbcore.GetDBInstance()

	// 首先尝试查找已存在的用户
	err = db.Where("sso_id = ?", ssoID).First(&user).Error
	if err == nil {
		return user, nil
	}

	// 如果找不到用户，返回明确的错误信息
	return models.User{}, fmt.Errorf("user not found: %s", ssoID)
}

func LegacyPasswordUserCount() (int64, error) {
	db := dbcore.GetDBInstance()
	var count int64
	if err := db.Model(&models.User{}).Where("passwd NOT LIKE ?", "$2%").Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func BindingExternalAccount(uuid string, sso_id string) error {
	db := dbcore.GetDBInstance()
	err := db.Model(&models.User{}).Where("uuid = ?", uuid).Update("sso_id", sso_id).Error
	if err != nil {
		return err
	}
	return nil
}

func UnbindExternalAccount(uuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Model(&models.User{}).Where("uuid = ?", uuid).Update("sso_id", "").Error
	if err != nil {
		return err
	}
	return nil
}

func HasSSOBoundAccount() (bool, error) {
	db := dbcore.GetDBInstance()
	var count int64
	if err := db.Model(&models.User{}).Where("TRIM(sso_id) <> ''").Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// UnbindExternalAccountSafely prevents concurrent requests from removing the
// final SSO binding when password login is disabled.
func UnbindExternalAccountSafely(uuid string) error {
	release := AcquireLoginMethodChangeLock()
	defer release()
	passwordLoginDisabled, err := config.GetAs[bool](config.DisablePasswordLoginKey, false)
	if err != nil {
		return fmt.Errorf("read password login configuration: %w", err)
	}
	return unbindExternalAccountWithState(uuid, passwordLoginDisabled)
}

func unbindExternalAccountWithState(uuid string, passwordLoginDisabled bool) error {
	if passwordLoginDisabled {
		db := dbcore.GetDBInstance()
		var otherBindings int64
		if err := db.Model(&models.User{}).
			Where("uuid <> ? AND TRIM(sso_id) <> ''", uuid).
			Count(&otherBindings).Error; err != nil {
			return err
		}
		if otherBindings == 0 {
			return ErrLastSSOBinding
		}
	}
	return UnbindExternalAccount(uuid)
}

func UpdateUser(uuid string, name, password, sso_type *string) error {
	db := dbcore.GetDBInstance()
	// Check if user exists
	var existingUser models.User
	result := db.Where("uuid = ?", uuid).First(&existingUser)
	if result.Error != nil {
		return fmt.Errorf("user not found: %s", uuid)
	}
	updates := make(map[string]interface{})
	if name != nil {
		updates["username"] = normalizeUsername(*name)
	}
	if password != nil {
		hashedPassword, err := hashPasswd(*password)
		if err != nil {
			return err
		}
		updates["passwd"] = hashedPassword
	}
	if sso_type != nil {
		updates["sso_type"] = *sso_type
	}
	updates["updated_at"] = models.FromTime(time.Now())
	err := db.Model(&models.User{}).Where("uuid = ?", uuid).Updates(updates).Error
	if err != nil {
		return err
	}
	if password != nil {
		// 仅失效目标用户自己的会话（review-fix S-M5）：原实现 DeleteAllSessions 会踢掉
		// 所有用户/管理员的会话，多管理员部署下误伤他人。改密后强制该用户重新认证即可。
		if err := DeleteSessionsByUUID(uuid); err != nil {
			return err
		}
	}
	return nil
}
