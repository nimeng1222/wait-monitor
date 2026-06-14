package public

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
