package accounts

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// create2FAUser 建一个启用了 2FA 的测试用户，返回 uuid 与 secret。
func create2FAUser(t *testing.T) (string, string) {
	t.Helper()
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: TwoFactorIssuer, AccountName: "test"})
	if err != nil {
		t.Fatalf("failed to generate totp secret: %v", err)
	}
	username := fmt.Sprintf("2fa-user-%d", time.Now().UnixNano())
	user := models.User{
		UUID:      uuid.NewString(),
		Username:  username,
		Passwd:    "x",
		TwoFactor: key.Secret(),
		CreatedAt: models.FromTime(time.Now()),
		UpdatedAt: models.FromTime(time.Now()),
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("failed to create 2fa user: %v", err)
	}
	t.Cleanup(func() { _ = DeleteAccountByUsername(username) })
	return user.UUID, key.Secret()
}

func reset2FAReplayState(uuid string) {
	twoFactorReplayMu.Lock()
	delete(twoFactorLastStep, uuid)
	twoFactorReplayMu.Unlock()
}

// TestVerify2FaRejectsSameCodeReplay 验证 S-M3：同一验证码在同一/相邻时间步内
// 重复提交必须被拒绝（TOTP Skew=1 会接受相邻步，仅靠"记录当前步"挡不住）。
func TestVerify2FaRejectsSameCodeReplay(t *testing.T) {
	id, secret := create2FAUser(t)
	reset2FAReplayState(id)

	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatalf("failed to generate code: %v", err)
	}

	ok, err := Verify2Fa(id, code)
	if err != nil || !ok {
		t.Fatalf("first use of valid code should succeed, ok=%v err=%v", ok, err)
	}
	// 同步重放：必须拒绝
	ok, err = Verify2Fa(id, code)
	if err != nil || ok {
		t.Fatalf("replayed code must be rejected, ok=%v err=%v", ok, err)
	}
}

// TestVerify2FaSkewWindowSemantics 验证 skew 窗口语义（S-M3 补刀的核心）：
//  1. 上一时间步的验证码经 Skew=1 校验仍可合法通过（时钟漂移容忍），
//     且必须按其"真实所属步"记录，而不是按当前步记录；
//  2. 用过上一步的码之后，当前步的新码仍应放行（ownStep > last）；
//  3. 上一步的旧码再次提交必须拒绝（ownStep <= last，跨步重放被堵住）。
func TestVerify2FaSkewWindowSemantics(t *testing.T) {
	id, secret := create2FAUser(t)
	reset2FAReplayState(id)

	step := time.Now().Unix() / twoFactorPeriodSeconds
	codePrev, err := totp.GenerateCodeCustom(secret, time.Unix((step-1)*twoFactorPeriodSeconds+twoFactorPeriodSeconds/2, 0), totp.ValidateOpts{
		Period: twoFactorPeriodSeconds, Skew: 0,
		Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1, Encoder: otp.EncoderDefault,
	})
	if err != nil {
		t.Fatalf("failed to generate prev-step code: %v", err)
	}

	// 1. 上一时间步的码：首次使用应放行（skew 容忍）
	ok, err := Verify2Fa(id, codePrev)
	if err != nil || !ok {
		t.Fatalf("prev-step code first use should succeed via skew tolerance, ok=%v err=%v", ok, err)
	}

	// 2. 当前步的新码：仍应放行（ownStep > last=prev step）。
	//    旧实现按"当前步"记录 last，会在这里把合法新码误杀。
	codeNow, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatalf("failed to generate current code: %v", err)
	}
	ok, err = Verify2Fa(id, codeNow)
	if err != nil || !ok {
		t.Fatalf("current-step code after prev-step use should succeed, ok=%v err=%v", ok, err)
	}

	// 3. 跨步重放：上一时间步的旧码再次提交，必须拒绝
	ok, err = Verify2Fa(id, codePrev)
	if err != nil || ok {
		t.Fatalf("cross-step replay must be rejected, ok=%v err=%v", ok, err)
	}
}

// TestPending2FASecretOneTimeConsume 验证 S-M4：暂存 secret 一次性消费、过期失效。
func TestPending2FASecretOneTimeConsume(t *testing.T) {
	id := uuid.NewString()

	StorePending2FASecret(id, "secret-abc")
	if got := ConsumePending2FASecret(id); got != "secret-abc" {
		t.Fatalf("first consume should return stored secret, got %q", got)
	}
	if got := ConsumePending2FASecret(id); got != "" {
		t.Fatalf("second consume must return empty (one-time), got %q", got)
	}

	// 手工构造一条已过期的暂存，验证惰性清理
	pending2FAMu.Lock()
	pending2FAStore[id] = pending2FA{secret: "expired", expiresAt: time.Now().Add(-time.Minute)}
	pending2FAMu.Unlock()
	if got := ConsumePending2FASecret(id); got != "" {
		t.Fatalf("expired pending secret must return empty, got %q", got)
	}
}
