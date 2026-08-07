package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/database/models"
)

// review-2026-07-27 复审：Enable2FA 的换绑分支要求"已启用 2FA 的账号必须出示当前
// 验证码"。原写法 `err == nil && user.TwoFactor != ""` 在数据库出错时把这个检查
// 静默跳过 —— fail-open，攻击者只需等一次 DB 抖动就能无验证码换绑。
// 修复后查询出错必须 500（fail-closed），不得继续走到换绑逻辑。
func TestEnable2FAFailsClosedWhenUserQueryErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalGetUser := adminGetUserByUUID
	defer func() {
		adminGetUserByUUID = originalGetUser
	}()

	adminGetUserByUUID = func(uuid string) (models.User, error) {
		return models.User{}, errors.New("database is down")
	}

	router := gin.New()
	router.POST("/api/admin/2fa/enable", func(c *gin.Context) {
		c.Set("uuid", "admin-1")
		Enable2FA(c)
	})

	payload := map[string]any{"code": "123456"}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "/api/admin/2fa/enable", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when the user query fails (fail-closed), got %d: %s", w.Code, w.Body.String())
	}
}
