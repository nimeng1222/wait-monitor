package public

import (
	"encoding/json"
	"io"
	"mime"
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

	loginAttemptMu        sync.Mutex
	loginAttemptsByIP     = map[string]*loginAttemptState{}
	loginAttemptsByIPUser = map[string]*loginAttemptState{}
	loginAttemptsByUser   = map[string]*loginAttemptState{}
	loginPasswordSlots    = make(chan struct{}, loginPasswordMaxConcurrent)
)

const (
	// Password verification is CPU-heavy. Reservations make the per-IP/user
	// decision atomic, while the global slots bound distributed bcrypt work.
	// review-2026-08-16 P2-5 / review-2026-12-10
	loginThrottleStateTTL              = 30 * time.Minute
	loginThrottleBaseDelay             = time.Second
	loginThrottleMaxDelay              = 5 * time.Minute
	loginThrottleFailureThreshold      = 3
	loginThrottleUserSoftThreshold     = 20
	loginThrottleUserSoftMaxDelay      = 2 * time.Second
	loginMaxInFlightPerIP              = 3
	loginMaxInFlightPerUser            = 3
	loginPasswordMaxConcurrent         = 8
	loginAttemptMapMaxEntries          = 10000
)

type loginAttemptState struct {
	Failures     int
	InFlight     int
	LastActivity time.Time
	LockUntil    time.Time
}

type loginAttemptReservation struct {
	ip       string
	ipUser   string
	username string
}

type loginAttemptOutcome uint8

const (
	loginAttemptCanceled loginAttemptOutcome = iota
	loginAttemptFailed
	loginAttemptSucceeded
)

func normalizeLoginUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func clearExpiredLoginAttempts(states map[string]*loginAttemptState, now time.Time) {
	for key, state := range states {
		if state == nil {
			delete(states, key)
			continue
		}
		if state.InFlight == 0 && now.Sub(state.LastActivity) > loginThrottleStateTTL && now.After(state.LockUntil) {
			delete(states, key)
		}
	}
}

func getLoginAttemptState(states map[string]*loginAttemptState, key string, now time.Time) *loginAttemptState {
	if key == "" {
		return nil
	}
	state, ok := states[key]
	if !ok {
		// review-2026-12-10: cap map size to prevent unbounded memory growth under IP/user floods.
		if len(states) >= loginAttemptMapMaxEntries {
			clearExpiredLoginAttempts(states, now)
		}
		if len(states) >= loginAttemptMapMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			found := false
			for k, s := range states {
				if s == nil {
					delete(states, k)
					continue
				}
				if s.InFlight > 0 {
					continue
				}
				if !found || s.LastActivity.Before(oldestTime) {
					oldestKey = k
					oldestTime = s.LastActivity
					found = true
				}
			}
			if found {
				delete(states, oldestKey)
			}
		}
		state = &loginAttemptState{LastActivity: now}
		states[key] = state
	}
	return state
}

func currentLoginDelay(failures int) time.Duration {
	if failures < loginThrottleFailureThreshold {
		return 0
	}
	delay := loginThrottleBaseDelay
	remainingDoublings := failures - loginThrottleFailureThreshold
	for remainingDoublings > 0 && delay < loginThrottleMaxDelay {
		if delay > loginThrottleMaxDelay/2 {
			return loginThrottleMaxDelay
		}
		delay *= 2
		remainingDoublings--
	}
	if delay > loginThrottleMaxDelay {
		return loginThrottleMaxDelay
	}
	return delay
}

func currentGlobalUserSoftDelay(failures int) time.Duration {
	if failures < loginThrottleUserSoftThreshold {
		return 0
	}
	delay := loginThrottleBaseDelay
	if failures >= loginThrottleUserSoftThreshold+5 {
		delay = loginThrottleUserSoftMaxDelay
	}
	return delay
}

func saturatedLoginAttemptPressure(failures, inFlight int) int {
	maxInt := int(^uint(0) >> 1)
	if failures >= maxInt-inFlight {
		return maxInt
	}
	return failures + inFlight
}

func refreshLoginAttemptLock(state *loginAttemptState, now time.Time) {
	if state == nil {
		return
	}
	state.LastActivity = now
	delay := currentLoginDelay(saturatedLoginAttemptPressure(state.Failures, state.InFlight))
	if delay == 0 {
		state.LockUntil = time.Time{}
		return
	}
	state.LockUntil = now.Add(delay)
}

func refreshGlobalUserSoftLock(state *loginAttemptState, now time.Time) {
	if state == nil {
		return
	}
	state.LastActivity = now
	delay := currentGlobalUserSoftDelay(saturatedLoginAttemptPressure(state.Failures, state.InFlight))
	if delay == 0 {
		state.LockUntil = time.Time{}
		return
	}
	state.LockUntil = now.Add(delay)
}

func loginIPUserKey(ip, username string) string {
	if ip == "" || username == "" {
		return ""
	}
	return ip + ":" + username
}

func reserveLoginAttempt(ip, username string, now time.Time) (*loginAttemptReservation, time.Duration) {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	clearExpiredLoginAttempts(loginAttemptsByIP, now)
	clearExpiredLoginAttempts(loginAttemptsByIPUser, now)
	clearExpiredLoginAttempts(loginAttemptsByUser, now)

	ipUser := loginIPUserKey(ip, username)

	// review-2026-12-10: strict lockout applies to (ip) and (ip:username) so
	// foreign attackers cannot lock out the legitimate admin's own IP; global
	// per-username state enforces in-flight cap + softer rate limit.
	var retryAfter time.Duration
	for _, state := range []*loginAttemptState{
		loginAttemptsByIP[ip],
		loginAttemptsByIPUser[ipUser],
		loginAttemptsByUser[username],
	} {
		if state != nil && state.LockUntil.After(now) {
			if delay := state.LockUntil.Sub(now); delay > retryAfter {
				retryAfter = delay
			}
		}
	}
	if retryAfter > 0 {
		return nil, retryAfter
	}
	if state := loginAttemptsByIP[ip]; state != nil && state.InFlight >= loginMaxInFlightPerIP {
		return nil, loginThrottleBaseDelay
	}
	if state := loginAttemptsByIPUser[ipUser]; state != nil && state.InFlight >= loginMaxInFlightPerIP {
		return nil, loginThrottleBaseDelay
	}
	if state := loginAttemptsByUser[username]; state != nil && state.InFlight >= loginMaxInFlightPerUser {
		return nil, loginThrottleBaseDelay
	}

	if state := getLoginAttemptState(loginAttemptsByIP, ip, now); state != nil {
		state.InFlight++
		refreshLoginAttemptLock(state, now)
	}
	if state := getLoginAttemptState(loginAttemptsByIPUser, ipUser, now); state != nil {
		state.InFlight++
		refreshLoginAttemptLock(state, now)
	}
	if state := getLoginAttemptState(loginAttemptsByUser, username, now); state != nil {
		state.InFlight++
		refreshGlobalUserSoftLock(state, now)
	}
	return &loginAttemptReservation{ip: ip, ipUser: ipUser, username: username}, 0
}

func completeLoginAttempt(reservation *loginAttemptReservation, outcome loginAttemptOutcome, now time.Time) {
	if reservation == nil {
		return
	}
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	for _, entry := range []struct {
		states  map[string]*loginAttemptState
		key     string
		refresh func(*loginAttemptState, time.Time)
	}{
		{states: loginAttemptsByIP, key: reservation.ip, refresh: refreshLoginAttemptLock},
		{states: loginAttemptsByIPUser, key: reservation.ipUser, refresh: refreshLoginAttemptLock},
		{states: loginAttemptsByUser, key: reservation.username, refresh: refreshGlobalUserSoftLock},
	} {
		if entry.key == "" {
			continue
		}
		state := entry.states[entry.key]
		if state == nil {
			continue
		}
		if state.InFlight > 0 {
			state.InFlight--
		}
		switch outcome {
		case loginAttemptFailed:
			maxInt := int(^uint(0) >> 1)
			if state.Failures < maxInt {
				state.Failures++
			}
		case loginAttemptSucceeded:
			state.Failures = 0
		}
		entry.refresh(state, now)
		if outcome == loginAttemptSucceeded && state.InFlight == 0 {
			delete(entry.states, entry.key)
		}
	}
}

func tryAcquireLoginPasswordSlot() (func(), bool) {
	select {
	case loginPasswordSlots <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-loginPasswordSlots })
		}, true
	default:
		return func() {}, false
	}
}

func loginRetryAfterSeconds(retryAfter time.Duration) int {
	seconds := int((retryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func respondLoginRateLimited(c *gin.Context, username string, retryAfter time.Duration, reason string) {
	c.Header("Retry-After", strconv.Itoa(loginRetryAfterSeconds(retryAfter)))
	auditLoginEvent(c.ClientIP(), "", reason+" for username:"+username, "auth")
	api.RespondError(c, http.StatusTooManyRequests, "Too many login attempts, please retry later")
}

func resetLoginAttemptStateForTests() {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()

	loginAttemptsByIP = map[string]*loginAttemptState{}
	loginAttemptsByIPUser = map[string]*loginAttemptState{}
	loginAttemptsByUser = map[string]*loginAttemptState{}
}

func isJSONContentType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(header))
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func Login(c *gin.Context) {
	// review-2026-11-30 N22: fail closed if DisablePasswordLogin config cannot be read.
	DisablePasswordLogin, err := getDisablePasswordLogin()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusServiceUnavailable, "Authentication service temporarily unavailable", err)
		return
	}
	if DisablePasswordLogin {
		api.RespondError(c, http.StatusForbidden, "Password login is disabled")
		return
	}
	// review-2026-12-10: require application/json Content-Type to prevent simple-form login CSRF.
	if !isJSONContentType(c.GetHeader("Content-Type")) {
		api.RespondError(c, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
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
	reservation, retryAfter := reserveLoginAttempt(c.ClientIP(), usernameKey, now)
	if reservation == nil {
		respondLoginRateLimited(c, usernameKey, retryAfter, "login rate limited")
		return
	}
	outcome := loginAttemptCanceled
	defer func() { completeLoginAttempt(reservation, outcome, loginNow()) }()

	releasePasswordSlot, admitted := tryAcquireLoginPasswordSlot()
	if !admitted {
		respondLoginRateLimited(c, usernameKey, loginThrottleBaseDelay, "login password capacity limited")
		return
	}

	uuid, success := func() (string, bool) {
		defer releasePasswordSlot()
		return checkLoginPassword(usernameKey, data.Password)
	}()
	if !success {
		outcome = loginAttemptFailed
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
			outcome = loginAttemptFailed
			auditLoginEvent(c.ClientIP(), uuid, "missing 2fa code for username:"+usernameKey, "auth")
			api.RespondError(c, http.StatusUnauthorized, "2FA code is required")
			return
		}
		if ok, err := accounts.Verify2Fa(uuid, data.TwoFa); err != nil || !ok {
			outcome = loginAttemptFailed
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
	utils.SetCookieSameSite(c, "session_token", session, 2592000, "/", "", true, http.SameSiteStrictMode)
	if err := api.RotateCSRFCookie(c); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to initialize CSRF token")
		return
	}
	outcome = loginAttemptSucceeded
	auditLoginEvent(c.ClientIP(), uuid, "logged in (password)", "login")
	api.RespondSuccess(c, nil)
}
func Logout(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" && session != "" {
		if uid, err := accounts.GetSession(session); err == nil {
			requesterUUID = uid
		}
	}
	if err := accounts.DeleteSession(session); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to revoke session", err)
		return
	}
	utils.SetCookieSameSite(c, "session_token", "", -1, "/", "", true, http.SameSiteStrictMode)
	api.ClearCSRFCookie(c)
	auditLoginEvent(c.ClientIP(), requesterUUID, "logged out", "logout")
	api.RespondSuccess(c, gin.H{"message": "logged out"})
}
