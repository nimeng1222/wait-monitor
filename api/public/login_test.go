package public

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/models"
)

func TestLogin(t *testing.T) {
	// 设置测试模式
	gin.SetMode(gin.TestMode)
	accounts.CreateAccount("testuser", "correctpassword")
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
				data, ok := response["data"].(map[string]interface{})
				assert.True(t, ok)
				setCookie, ok := data["set-cookie"].(map[string]interface{})
				assert.True(t, ok)
				assert.NotEmpty(t, setCookie["session_token"])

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
			} else {
				assert.Equal(t, tt.expectedBody, response)
			}
		})
	}
	// 清除测试数据
	accounts.DeleteAccountByUsername("testuser")
	accounts.DeleteAllSessions()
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
