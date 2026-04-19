package public

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/wait/wait/api"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils"

	"github.com/gin-gonic/gin"
)

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TwoFa    string `json:"2fa_code"`
}

var (
	getDisablePasswordLogin = func() (bool, error) {
		return config.GetAs[bool](config.DisablePasswordLoginKey, false)
	}
	checkLoginPassword  = accounts.CheckPassword
	loadLoginUserByUUID = accounts.GetUserByUUID
)

func Login(c *gin.Context) {
	DisablePasswordLogin, _ := getDisablePasswordLogin()
	if DisablePasswordLogin {
		api.RespondError(c, http.StatusForbidden, "Password login is disabled")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) // 1MB
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}
	var data LoginRequest
	err = json.Unmarshal(bodyBytes, &data)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}
	if data.Username == "" || data.Password == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: Username and password are required")
		return
	}

	uuid, success := checkLoginPassword(data.Username, data.Password)
	if !success {
		api.RespondError(c, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	// 2FA
	user, err := loadLoginUserByUUID(uuid)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to load user information")
		return
	}
	if user.TwoFactor != "" { // 开启了2FA
		if data.TwoFa == "" {
			api.RespondError(c, http.StatusUnauthorized, "2FA code is required")
			return
		}
		if ok, err := accounts.Verify2Fa(uuid, data.TwoFa); err != nil || !ok {
			api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
			return
		}
	}
	// Create session
	session, err := accounts.CreateSession(uuid, 2592000, c.Request.UserAgent(), c.ClientIP(), "password")
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to create session: "+err.Error())
		return
	}
	utils.SetCookieSameSite(c, "session_token", session, 2592000, "/", "", true, http.SameSiteStrictMode)
	auditlog.Log(c.ClientIP(), uuid, "logged in (password)", "login")
	api.RespondSuccess(c, gin.H{"set-cookie": gin.H{"session_token": session}})
}
func Logout(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	accounts.DeleteSession(session)
	utils.SetCookieSameSite(c, "session_token", "", -1, "/", "", true, http.SameSiteStrictMode)
	auditlog.Log(c.ClientIP(), "", "logged out", "logout")
	api.RespondSuccess(c, gin.H{"message": "logged out"})
}
