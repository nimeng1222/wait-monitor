package public

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/models"
)

func TestLogin(t *testing.T) {
	// 设置测试模式
	gin.SetMode(gin.TestMode)
	account, err := accounts.CreateAccount("testuser", "correctpassword")
	if err != nil {
		t.Fatalf("failed to create test account: %v", err)
	}
	defer func() {
		_ = accounts.DeleteAccountByUsername(account.Username)
		_ = accounts.DeleteAllSessions()
	}()
	tests := []struct {
		name           string
		requestBody    LoginRequest
		expectedStatus int
		expectedBody   map[string]interface{}
	}{
		{
			name: "成功登录",
			requestBody: LoginRequest{
				Username: "testuser",
				Password: "correctpassword",
			},
			expectedStatus: http.StatusOK,
			expectedBody: map[string]interface{}{
				"status": "success",
			},
		},
		{
			name: "无效的请求体",
			requestBody: LoginRequest{
				Username: "",
				Password: "",
			},
			expectedStatus: http.StatusBadRequest,
			expectedBody: map[string]interface{}{
				"status":  "error",
				"message": "Invalid request body: Username and password are required",
			},
		},
		{
			name: "错误的凭据",
			requestBody: LoginRequest{
				Username: "wronguser",
				Password: "wrongpassword",
			},
			expectedStatus: http.StatusUnauthorized,
			expectedBody: map[string]interface{}{
				"status":  "error",
				"message": "Invalid credentials",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 创建测试路由
			router := gin.New()
			router.POST("/login", Login)

			// 创建测试请求
			jsonBody, _ := json.Marshal(tt.requestBody)
			req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")

			// 创建响应记录器
			w := httptest.NewRecorder()

			// 执行请求
			router.ServeHTTP(w, req)

			// 断言状态码
			assert.Equal(t, tt.expectedStatus, w.Code)

			// 解析响应体
			var response map[string]interface{}
			err := json.Unmarshal(w.Body.Bytes(), &response)
			assert.NoError(t, err)

			// 断言响应体
			if tt.expectedStatus == http.StatusOK {
				assert.Equal(t, tt.expectedBody["status"], response["status"])
				data, hasData := response["data"]
				if hasData {
					if dataMap, ok := data.(map[string]interface{}); ok {
						_, hasSessionToken := dataMap["session_token"]
						assert.False(t, hasSessionToken)
						if setCookie, ok := dataMap["set-cookie"].(map[string]interface{}); ok {
							_, hasNestedToken := setCookie["session_token"]
							assert.False(t, hasNestedToken)
						}
					}
				}

				var sessionCookie *http.Cookie
				for _, cookie := range w.Result().Cookies() {
					if cookie.Name == "session_token" {
						sessionCookie = cookie
						break
					}
				}
				if assert.NotNil(t, sessionCookie) {
					assert.True(t, sessionCookie.HttpOnly)
					assert.Equal(t, http.SameSiteStrictMode, sessionCookie.SameSite)
				}
				var csrfCookie *http.Cookie
				for _, cookie := range w.Result().Cookies() {
					if cookie.Name == "csrf_token" {
						csrfCookie = cookie
						break
					}
				}
				if assert.NotNil(t, csrfCookie) {
					assert.False(t, csrfCookie.HttpOnly)
					assert.Equal(t, http.SameSiteStrictMode, csrfCookie.SameSite)
				}
			} else {
				assert.Equal(t, tt.expectedBody, response)
			}
		})
	}
}

func TestLoginRateLimitAndFailureAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalGetDisablePasswordLogin := getDisablePasswordLogin
	originalCheckLoginPassword := checkLoginPassword
	originalLoadLoginUserByUUID := loadLoginUserByUUID
	originalLoginNow := loginNow
	originalAuditLoginEvent := auditLoginEvent
	resetLoginAttemptStateForTests()
	getDisablePasswordLogin = func() (bool, error) { return false, nil }
	checkLoginPassword = func(username, passwd string) (string, bool) {
		return "", false
	}
	loadLoginUserByUUID = func(uuid string) (models.User, error) {
		return models.User{}, nil
	}
	fakeNow := time.Date(2026, 4, 19, 17, 30, 0, 0, time.UTC)
	loginNow = func() time.Time { return fakeNow }
	var auditMessages []string
	auditLoginEvent = func(ip, uuid, message, msgType string) {
		auditMessages = append(auditMessages, msgType+":"+message)
	}
	defer func() {
		getDisablePasswordLogin = originalGetDisablePasswordLogin
		checkLoginPassword = originalCheckLoginPassword
		loadLoginUserByUUID = originalLoadLoginUserByUUID
		loginNow = originalLoginNow
		auditLoginEvent = originalAuditLoginEvent
		resetLoginAttemptStateForTests()
	}()

	router := gin.New()
	router.POST("/login", Login)

	requestBody := LoginRequest{
		Username: "rate_user",
		Password: "wrongpassword",
	}
	jsonBody, _ := json.Marshal(requestBody)

	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.10:1234"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}

	req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.10:1234"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "1", w.Header().Get("Retry-After"))
	assert.True(t, len(auditMessages) >= 4)
	assert.True(t, strings.Contains(strings.Join(auditMessages, "\n"), "failed login for username:rate_user"))
	assert.True(t, strings.Contains(strings.Join(auditMessages, "\n"), "login rate limited for username:rate_user"))
}

func TestLoginCaseInsensitive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account, err := accounts.CreateAccount("TestUser", "correctpassword")
	if err != nil {
		t.Fatalf("failed to create test account: %v", err)
	}
	defer func() {
		_ = accounts.DeleteAccountByUsername(account.Username)
		_ = accounts.DeleteAllSessions()
	}()

	// The account should be stored with a lowercase username.
	if account.Username != "testuser" {
		t.Fatalf("expected username to be normalized to lowercase, got %q", account.Username)
	}

	router := gin.New()
	router.POST("/login", Login)

	// Login with a different case should still succeed.
	jsonBody, _ := json.Marshal(LoginRequest{
		Username: "TESTUSER",
		Password: "correctpassword",
	})
	req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var response map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, "success", response["status"])
}

func TestLoginFailsWhenUserLookupFailsAfterPasswordCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)

	originalGetDisablePasswordLogin := getDisablePasswordLogin
	originalCheckLoginPassword := checkLoginPassword
	originalLoadLoginUserByUUID := loadLoginUserByUUID
	getDisablePasswordLogin = func() (bool, error) {
		return false, nil
	}
	checkLoginPassword = func(username, passwd string) (string, bool) {
		if username == "testuser_lookup_error" && passwd == "correctpassword" {
			return "user-1", true
		}
		return "", false
	}
	loadLoginUserByUUID = func(uuid string) (models.User, error) {
		return models.User{}, errors.New("database unavailable")
	}
	defer func() {
		getDisablePasswordLogin = originalGetDisablePasswordLogin
		checkLoginPassword = originalCheckLoginPassword
		loadLoginUserByUUID = originalLoadLoginUserByUUID
	}()

	router := gin.New()
	router.POST("/login", Login)

	jsonBody, _ := json.Marshal(LoginRequest{
		Username: "testuser_lookup_error",
		Password: "correctpassword",
	})
	req, _ := http.NewRequest("POST", "/login", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)

	var response map[string]interface{}
	err := json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, map[string]interface{}{
		"status":  "error",
		"message": "Failed to load user information",
	}, response)
}

func TestCurrentLoginDelaySaturatesWithoutOverflow(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	if got := currentLoginDelay(maxInt); got != loginThrottleMaxDelay {
		t.Fatalf("currentLoginDelay(maxInt) = %v, want %v", got, loginThrottleMaxDelay)
	}
	if got := currentLoginDelay(loginThrottleFailureThreshold - 1); got != 0 {
		t.Fatalf("delay below threshold = %v, want 0", got)
	}
	if got := saturatedLoginAttemptPressure(maxInt, loginMaxInFlightPerIP); got != maxInt {
		t.Fatalf("saturated pressure = %d, want %d", got, maxInt)
	}
}

func TestReserveLoginAttemptCountsInFlightAtomically(t *testing.T) {
	resetLoginAttemptStateForTests()
	t.Cleanup(resetLoginAttemptStateForTests)
	now := time.Date(2026, 8, 17, 20, 0, 0, 0, time.UTC)

	reservations := make([]*loginAttemptReservation, 0, loginThrottleFailureThreshold)
	for i := 0; i < loginThrottleFailureThreshold; i++ {
		reservation, retryAfter := reserveLoginAttempt("192.0.2.1", "same-user", now)
		if reservation == nil || retryAfter != 0 {
			t.Fatalf("reservation %d rejected with retryAfter=%v", i+1, retryAfter)
		}
		reservations = append(reservations, reservation)
	}
	if reservation, retryAfter := reserveLoginAttempt("192.0.2.1", "same-user", now); reservation != nil || retryAfter <= 0 {
		t.Fatalf("expected concurrent attempt to be rejected, reservation=%v retryAfter=%v", reservation, retryAfter)
	}

	loginAttemptMu.Lock()
	ipState := *loginAttemptsByIP["192.0.2.1"]
	userState := *loginAttemptsByUser["same-user"]
	loginAttemptMu.Unlock()
	if ipState.InFlight != loginThrottleFailureThreshold || userState.InFlight != loginThrottleFailureThreshold {
		t.Fatalf("expected %d in-flight reservations, got IP=%d user=%d", loginThrottleFailureThreshold, ipState.InFlight, userState.InFlight)
	}

	for _, reservation := range reservations {
		completeLoginAttempt(reservation, loginAttemptCanceled, now)
	}
}

func TestLoginPasswordSlotsBoundGlobalConcurrency(t *testing.T) {
	releases := make([]func(), 0, loginPasswordMaxConcurrent)
	for i := 0; i < loginPasswordMaxConcurrent; i++ {
		release, ok := tryAcquireLoginPasswordSlot()
		if !ok {
			t.Fatalf("password slot %d was rejected", i+1)
		}
		releases = append(releases, release)
	}
	if _, ok := tryAcquireLoginPasswordSlot(); ok {
		t.Fatalf("password slot %d should be rejected", loginPasswordMaxConcurrent+1)
	}

	releases[0]()
	releases[0]()
	if release, ok := tryAcquireLoginPasswordSlot(); !ok {
		t.Fatal("released password slot was not reusable")
	} else {
		release()
	}
	for _, release := range releases[1:] {
		release()
	}
}

func TestSuccessfulLoginReservationPreservesConcurrentAttempt(t *testing.T) {
	resetLoginAttemptStateForTests()
	t.Cleanup(resetLoginAttemptStateForTests)
	now := time.Date(2026, 8, 17, 20, 0, 0, 0, time.UTC)

	first, _ := reserveLoginAttempt("192.0.2.2", "same-user", now)
	second, _ := reserveLoginAttempt("192.0.2.2", "same-user", now)
	completeLoginAttempt(first, loginAttemptSucceeded, now)
	completeLoginAttempt(second, loginAttemptFailed, now)

	loginAttemptMu.Lock()
	ipState := *loginAttemptsByIP["192.0.2.2"]
	userState := *loginAttemptsByUser["same-user"]
	loginAttemptMu.Unlock()
	if ipState.Failures != 1 || userState.Failures != 1 || ipState.InFlight != 0 || userState.InFlight != 0 {
		t.Fatalf("concurrent failure was lost after success: IP=%+v user=%+v", ipState, userState)
	}
}

func TestLoginRejectsBeforePasswordCheckWhenGlobalSlotsAreFull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetLoginAttemptStateForTests()
	t.Cleanup(resetLoginAttemptStateForTests)

	releases := make([]func(), 0, loginPasswordMaxConcurrent)
	for i := 0; i < loginPasswordMaxConcurrent; i++ {
		release, ok := tryAcquireLoginPasswordSlot()
		if !ok {
			t.Fatalf("fill password slot %d", i+1)
		}
		releases = append(releases, release)
	}
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
	})

	originalGetDisablePasswordLogin := getDisablePasswordLogin
	originalCheckLoginPassword := checkLoginPassword
	originalAuditLoginEvent := auditLoginEvent
	getDisablePasswordLogin = func() (bool, error) { return false, nil }
	var passwordChecks atomic.Int64
	checkLoginPassword = func(username, password string) (string, bool) {
		passwordChecks.Add(1)
		return "", false
	}
	auditLoginEvent = func(ip, uuid, message, msgType string) {}
	t.Cleanup(func() {
		getDisablePasswordLogin = originalGetDisablePasswordLogin
		checkLoginPassword = originalCheckLoginPassword
		auditLoginEvent = originalAuditLoginEvent
	})

	router := gin.New()
	router.POST("/login", Login)
	body, _ := json.Marshal(LoginRequest{Username: "capacity-user", Password: "password"})
	request := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "192.0.2.50:1234"
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want 1", recorder.Header().Get("Retry-After"))
	}
	if got := passwordChecks.Load(); got != 0 {
		t.Fatalf("password check ran %d times while capacity was full", got)
	}
}

// TestLoginFailsClosedWhenDisablePasswordLoginErrors verifies review-2026-11-30 N22.
func TestLoginFailsClosedWhenDisablePasswordLoginErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	original := getDisablePasswordLogin
	getDisablePasswordLogin = func() (bool, error) {
		return false, errors.New("sqlite read error")
	}
	t.Cleanup(func() { getDisablePasswordLogin = original })

	router := gin.New()
	router.POST("/login", Login)
	body, _ := json.Marshal(LoginRequest{Username: "admin", Password: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when disable_password_login lookup errors, got %d: %s", w.Code, w.Body.String())
	}
}

func TestLoginRequiresJSONContentTypeAndRotatesCSRF(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetLoginAttemptStateForTests()
	t.Cleanup(resetLoginAttemptStateForTests)

	account, err := accounts.CreateAccount("csrf_rotate_user", "correctpassword")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	t.Cleanup(func() {
		_ = accounts.DeleteAccountByUsername(account.Username)
		_ = accounts.DeleteAllSessions()
	})

	router := gin.New()
	router.POST("/login", Login)

	body, _ := json.Marshal(LoginRequest{Username: "csrf_rotate_user", Password: "correctpassword"})

	// Non-JSON content type rejected with 415.
	badReq := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
	badReq.Header.Set("Content-Type", "text/plain")
	badW := httptest.NewRecorder()
	router.ServeHTTP(badW, badReq)
	if badW.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain, got %d", badW.Code)
	}

	// JSON with charset accepted and rotates pre-existing CSRF cookie.
	okReq := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
	okReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	okReq.AddCookie(&http.Cookie{Name: "csrf_token", Value: "stale-pre-login-csrf"})
	okW := httptest.NewRecorder()
	router.ServeHTTP(okW, okReq)
	if okW.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", okW.Code, okW.Body.String())
	}
	var rotatedCSRF string
	for _, ck := range okW.Result().Cookies() {
		if ck.Name == "csrf_token" {
			rotatedCSRF = ck.Value
		}
	}
	if rotatedCSRF == "" || rotatedCSRF == "stale-pre-login-csrf" {
		t.Fatalf("expected fresh rotated csrf_token cookie, got %q", rotatedCSRF)
	}
}

func TestLoginForeignIPFailuresDoNotLockOutAdminIPAndMapsAreBounded(t *testing.T) {
	resetLoginAttemptStateForTests()
	t.Cleanup(resetLoginAttemptStateForTests)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Attacker fails 5 times from foreign IP 198.51.100.1 -> attacker IP locked.
	for i := 0; i < 3; i++ {
		res, retryAfter := reserveLoginAttempt("198.51.100.1", "admin", now)
		if res == nil || retryAfter != 0 {
			t.Fatalf("foreign attempt %d unexpectedly blocked: %v", i+1, retryAfter)
		}
		completeLoginAttempt(res, loginAttemptFailed, now)
	}
	if res, retryAfter := reserveLoginAttempt("198.51.100.1", "admin", now); res != nil || retryAfter <= 0 {
		t.Fatalf("attacker IP should be locked out, got res=%v retryAfter=%v", res, retryAfter)
	}

	// Legitimate admin from a different IP is NOT locked out!
	adminRes, retryAfter := reserveLoginAttempt("203.0.113.99", "admin", now)
	if adminRes == nil || retryAfter != 0 {
		t.Fatalf("legitimate admin IP was locked out by foreign IP failures: retryAfter=%v", retryAfter)
	}
	completeLoginAttempt(adminRes, loginAttemptSucceeded, now)

	// Verify map cap eviction keeps size <= loginAttemptMapMaxEntries.
	loginAttemptMu.Lock()
	for i := 0; i < loginAttemptMapMaxEntries+5; i++ {
		st := getLoginAttemptState(loginAttemptsByIP, "ip-"+strconv.Itoa(i), now.Add(time.Duration(i)*time.Millisecond))
		st.LastActivity = now.Add(time.Duration(i) * time.Millisecond)
	}
	size := len(loginAttemptsByIP)
	loginAttemptMu.Unlock()
	if size > loginAttemptMapMaxEntries {
		t.Fatalf("loginAttemptsByIP exceeded max entries: %d > %d", size, loginAttemptMapMaxEntries)
	}
}

func TestLogoutAuditsRequesterUUID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origAudit := auditLoginEvent
	t.Cleanup(func() { auditLoginEvent = origAudit })
	var loggedUUID, loggedType string
	auditLoginEvent = func(_, uuid, _, msgType string) {
		loggedUUID = uuid
		loggedType = msgType
	}

	router := gin.New()
	router.POST("/logout", func(c *gin.Context) {
		c.Set("uuid", "admin-uuid-123")
		Logout(c)
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/logout", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if loggedUUID != "admin-uuid-123" || loggedType != "logout" {
		t.Fatalf("expected audit uuid=admin-uuid-123 type=logout, got uuid=%q type=%q", loggedUUID, loggedType)
	}
}
