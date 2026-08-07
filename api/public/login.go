package public

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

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
	loginNow            = time.Now
	auditLoginEvent     = auditlog.Log

	loginAttemptMu      sync.Mutex
	loginAttemptsByIP   = map[string]*loginAttemptState{}
	loginAttemptsByUser = map[string]*loginAttemptState{}
)

const (
	loginThrottleStateTTL         = 30 * time.Minute
	loginThrottleBaseDelay        = time.Second
	loginThrottleMaxDelay         = 5 * time.Minute
	loginThrottleFailureThreshold = 3
)

type loginAttemptState struct {
	Failures    int
	LastFailure time.Time
	LockUntil   time.Time
}

func normalizeLoginUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func clearExpiredLoginAttempts(states map[string]*loginAttemptState, now time.Time) {
	for key, state := range states {
		if state == nil {
			delete(states, key)
			continue
		}
		if now.Sub(state.LastFailure) > loginThrottleStateTTL && now.After(state.LockUntil) {
			delete(states, key)
		}
	}
}

func getLoginAttemptState(states map[string]*loginAttemptState, key string) *loginAttemptState {
	if key == "" {
		return nil
	}
	state, ok := states[key]
	if !ok {
		state = &loginAttemptState{}
		states[key] = state
	}
	return state
}

func currentLoginDelay(failures int) time.Duration {
	if failures < loginThrottleFailureThreshold {
		return 0
	}
	delay := loginThrottleBaseDelay << (failures - loginThrottleFailureThreshold)
	if delay > loginThrottleMaxDelay {
		return loginThrottleMaxDelay
	}
	return delay
}

func getLoginThrottleDelay(ip, username string, now time.Time) time.Duration {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	clearExpiredLoginAttempts(loginAttemptsByIP, now)
	clearExpiredLoginAttempts(loginAttemptsByUser, now)

	var maxDelay time.Duration
	if state := loginAttemptsByIP[ip]; state != nil && state.LockUntil.After(now) {
		maxDelay = state.LockUntil.Sub(now)
	}
	if state := loginAttemptsByUser[username]; state != nil && state.LockUntil.After(now) {
		userDelay := state.LockUntil.Sub(now)
		if userDelay > maxDelay {
			maxDelay = userDelay
		}
	}
	return maxDelay
}

func noteLoginFailure(ip, username string, now time.Time) {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	for _, pair := range []struct {
		states map[string]*loginAttemptState
		key    string
	}{
		{states: loginAttemptsByIP, key: ip},
		{states: loginAttemptsByUser, key: username},
	} {
		state := getLoginAttemptState(pair.states, pair.key)
		if state == nil {
			continue
		}
		state.Failures++
		state.LastFailure = now
		if delay := currentLoginDelay(state.Failures); delay > 0 {
			state.LockUntil = now.Add(delay)
		}
	}
}

func clearLoginFailures(ip, username string) {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	delete(loginAttemptsByIP, ip)
	delete(loginAttemptsByUser, username)
}

func resetLoginAttemptStateForTests() {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	loginAttemptsByIP = map[string]*loginAttemptState{}
	loginAttemptsByUser = map[string]*loginAttemptState{}
}

func Login(c *gin.Context) {
	DisablePasswordLogin, _ := getDisablePasswordLogin()
	if DisablePasswordLogin {
		api.RespondError(c, http.StatusForbidden, "Password login is disabled")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) // 1MB
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	var data LoginRequest
	err = json.Unmarshal(bodyBytes, &data)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}
	if data.Username == "" || data.Password == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: Username and password are required")
		return
	}
	usernameKey := normalizeLoginUsername(data.Username)
	now := loginNow()
	if retryAfter := getLoginThrottleDelay(c.ClientIP(), usernameKey, now); retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(max(1, int(retryAfter.Round(time.Second).Seconds()))))
		auditLoginEvent(c.ClientIP(), "", "login rate limited for username:"+usernameKey, "auth")
		api.RespondError(c, http.StatusTooManyRequests, "Too many login attempts, please retry later")
		return
	}

	uuid, success := checkLoginPassword(usernameKey, data.Password)
	if !success {
		noteLoginFailure(c.ClientIP(), usernameKey, now)
		auditLoginEvent(c.ClientIP(), "", "failed login for username:"+usernameKey, "auth")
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
			noteLoginFailure(c.ClientIP(), usernameKey, now)
			auditLoginEvent(c.ClientIP(), uuid, "missing 2fa code for username:"+usernameKey, "auth")
			api.RespondError(c, http.StatusUnauthorized, "2FA code is required")
			return
		}
		if ok, err := accounts.Verify2Fa(uuid, data.TwoFa); err != nil || !ok {
			noteLoginFailure(c.ClientIP(), usernameKey, now)
			auditLoginEvent(c.ClientIP(), uuid, "failed 2fa verification for username:"+usernameKey, "auth")
			api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
			return
		}
	}
	// Create session
	session, err := accounts.CreateSession(uuid, 2592000, c.Request.UserAgent(), c.ClientIP(), "password")
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to create session", err)
		return
	}
	clearLoginFailures(c.ClientIP(), usernameKey)
	utils.SetCookieSameSite(c, "session_token", session, 2592000, "/", "", true, http.SameSiteStrictMode)
	if err := api.EnsureCSRFCookie(c); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to initialize CSRF token")
		return
	}
	auditLoginEvent(c.ClientIP(), uuid, "logged in (password)", "login")
	api.RespondSuccess(c, nil)
}
func Logout(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	if err := accounts.DeleteSession(session); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to revoke session", err)
		return
	}
	utils.SetCookieSameSite(c, "session_token", "", -1, "/", "", true, http.SameSiteStrictMode)
	api.ClearCSRFCookie(c)
	auditLoginEvent(c.ClientIP(), "", "logged out", "logout")
	api.RespondSuccess(c, gin.H{"message": "logged out"})
}
