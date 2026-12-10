package accounts

import (
	"errors"
	"fmt"
	"image"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/secretstore"
)

var (
	TwoFactorIssuer = "wait"

	// twoFactorReplayMu 保护 twoFactorLastStep：记录每个用户最近一次成功验证的 TOTP 时间步，
	// 用于拒绝同一时间步内的验证码复用（review-fix S-M3）。单实例 SQLite 部署下内存态足够；
	// 用户数很少，map 不会显著增长。
	twoFactorReplayMu sync.Mutex
	twoFactorLastStep = map[string]int64{}
)

const twoFactorPeriodSeconds = 30

func Generate2Fa() (string, image.Image, error) {
	otp, err := totp.Generate(totp.GenerateOpts{
		Issuer:      TwoFactorIssuer,
		AccountName: "wait",
	})
	if err != nil {
		return "", nil, err
	}
	img, err := otp.Image(250, 250)
	if err != nil {
		return "", nil, err
	}
	return otp.Secret(), img, nil
}

// encrypt2FASecret encrypts a TOTP secret using secretstore; already-encrypted
// values (v1: prefix) are returned unchanged for idempotency. review-2026-12-10
func encrypt2FASecret(secret string) (string, error) {
	if secret == "" {
		return "", errors.New("2fa secret must not be empty")
	}
	if strings.HasPrefix(secret, secretstore.CipherPrefix) {
		return secret, nil
	}
	return secretstore.Encrypt(secret)
}

// decrypt2FASecret decrypts a stored TOTP secret. Legacy plaintext values
// without the cipher prefix remain readable until migrated; encrypted values
// fail closed on decryption error. review-2026-12-10
func decrypt2FASecret(stored string) (string, error) {
	if !strings.HasPrefix(stored, secretstore.CipherPrefix) {
		return stored, nil
	}
	return secretstore.Decrypt(stored)
}

func Enable2Fa(uuid, secret string) error {
	encrypted, err := encrypt2FASecret(secret)
	if err != nil {
		return err
	}
	db := dbcore.GetDBInstance()
	return db.Model(&models.User{}).Where("uuid = ?", uuid).Update("two_factor", encrypted).Error
}

// MigrateLegacy2FASecrets performs an idempotent startup migration encrypting
// all non-empty plaintext users.two_factor secrets with secretstore.
// review-2026-12-10
func MigrateLegacy2FASecrets() error {
	db := dbcore.GetDBInstance()
	if db == nil || !db.Migrator().HasTable(&models.User{}) {
		return nil
	}
	var users []models.User
	if err := db.Select("uuid, two_factor").Where("two_factor <> ''").Find(&users).Error; err != nil {
		return fmt.Errorf("list users for 2fa secret migration: %w", err)
	}
	for _, user := range users {
		if strings.TrimSpace(user.TwoFactor) == "" || strings.HasPrefix(user.TwoFactor, secretstore.CipherPrefix) {
			continue
		}
		encrypted, err := encrypt2FASecret(user.TwoFactor)
		if err != nil {
			return fmt.Errorf("encrypt legacy 2fa secret for user %q: %w", user.UUID, err)
		}
		if err := db.Model(&models.User{}).Where("uuid = ?", user.UUID).Update("two_factor", encrypted).Error; err != nil {
			return fmt.Errorf("update legacy 2fa secret for user %q: %w", user.UUID, err)
		}
	}
	return nil
}

func Verify2Fa(uuid, code string) (bool, error) {
	db := dbcore.GetDBInstance()
	var user models.User
	err := db.Where("uuid = ?", uuid).First(&user).Error
	if err != nil {
		return false, err
	}

	if user.TwoFactor == "" {
		return false, nil // 用户未启用2FA
	}

	// review-2026-12-10: decrypt v1:-prefixed secrets and fail closed on error.
	secret, err := decrypt2FASecret(user.TwoFactor)
	if err != nil {
		return false, err
	}

	valid := totp.Validate(code, secret)
	if !valid {
		return false, nil
	}

	// 重放防护（review-fix S-M3）：记录每个用户最近一次成功验证的时间步，拒绝复用。
	// 注意 totp.Validate 默认 Skew=1 会接受相邻时间步——同一码在上一步用过，
	// 当前步仍能通过校验。因此先用 Skew=0 精确定位验证码真正所属的时间步，
	// 再与最近成功步比较（正常用户不会 30s 内二次登录）。
	// 内存态：进程重启后窗口期（≤30s）内理论可重放一次，单实例 SQLite 部署下可接受。
	opts := totp.ValidateOpts{
		Period:    twoFactorPeriodSeconds,
		Skew:      0,
		Digits:    otp.DigitsSix,
		Algorithm: otp.AlgorithmSHA1,
		Encoder:   otp.EncoderDefault,
	}
	step := time.Now().Unix() / twoFactorPeriodSeconds
	ownStep := int64(-1)
	for _, cand := range []int64{step - 1, step, step + 1} {
		if ok, _ := totp.ValidateCustom(code, secret, time.Unix(cand*twoFactorPeriodSeconds+twoFactorPeriodSeconds/2, 0), opts); ok {
			ownStep = cand
			break
		}
	}
	if ownStep == -1 {
		return false, nil
	}

	twoFactorReplayMu.Lock()
	defer twoFactorReplayMu.Unlock()
	if last, ok := twoFactorLastStep[uuid]; ok && ownStep <= last {
		return false, nil
	}
	twoFactorLastStep[uuid] = ownStep

	return true, nil
}

func Disable2Fa(uuid string) error {
	db := dbcore.GetDBInstance()
	return db.Model(&models.User{}).Where("uuid = ?", uuid).Update("two_factor", "").Error
}

// pending2FA 暂存某用户启用 2FA 流程中尚未确认的 TOTP secret。
type pending2FA struct {
	secret    string
	expiresAt time.Time
}

var (
	pending2FAMu    sync.Mutex
	pending2FAStore = map[string]pending2FA{}
)

const pending2FATTL = 10 * time.Minute

func prune2FAExpiredLocked(now time.Time) {
	for k, v := range pending2FAStore {
		if now.After(v.expiresAt) {
			delete(pending2FAStore, k)
		}
	}
}

// StorePending2FASecret 服务端短时暂存启用流程中的 secret（review-fix S-M4）。
// 原实现把 secret 放进客户端 Cookie 往返传输，非 HTTPS 下可能被截获。
func StorePending2FASecret(uuid, secret string) {
	pending2FAMu.Lock()
	defer pending2FAMu.Unlock()
	now := time.Now()
	prune2FAExpiredLocked(now)
	pending2FAStore[uuid] = pending2FA{secret: secret, expiresAt: now.Add(pending2FATTL)}
}

// ConsumePending2FASecret 取出并删除某用户暂存的 secret（一次性）；过期或不存在返回 ""。
func ConsumePending2FASecret(uuid string) string {
	pending2FAMu.Lock()
	defer pending2FAMu.Unlock()
	now := time.Now()
	prune2FAExpiredLocked(now)
	p, ok := pending2FAStore[uuid]
	delete(pending2FAStore, uuid)
	if !ok || now.After(p.expiresAt) {
		return ""
	}
	return p.secret
}
