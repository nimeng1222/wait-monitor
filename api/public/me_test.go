package public

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/models"
)

func TestGetMe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalGetMeSessionUUID := getMeSessionUUID
	originalGetMeUserByUUID := getMeUserByUUID
	getMeSessionUUID = func(session string) (string, error) {
		switch session {
		case "valid_session":
			return "user-1", nil
		case "deleted_user_session":
			return "user-2", nil
		default:
			return "", errors.New("session not found")
		}
	}
	getMeUserByUUID = func(uuid string) (models.User, error) {
		switch uuid {
		case "user-1":
			return models.User{
				UUID:     "user-1",
				Username: "testuser",
				SSOType:  "",
				SSOID:    "",
			}, nil
		default:
			return models.User{}, errors.New("user not found")
		}
	}
	defer func() {
		getMeSessionUUID = originalGetMeSessionUUID
		getMeUserByUUID = originalGetMeUserByUUID
	}()

	tests := []struct {
		name           string
		sessionToken   string
		expectedStatus int
		expectedBody   map[string]interface{}
	}{
		{
			name:           "有效的会话",
			sessionToken:   "valid_session",
			expectedStatus: http.StatusOK,
			expectedBody: map[string]interface{}{
				"username":    "testuser",
				"logged_in":   true,
				"uuid":        "user-1",
				"sso_type":    "",
				"sso_id":      "",
				"2fa_enabled": false,
			},
		},
		{
			name:           "无效的会话",
			sessionToken:   "invalid_token",
			expectedStatus: http.StatusOK,
			expectedBody: map[string]interface{}{
				"username":  "Guest",
				"logged_in": false,
			},
		},
		{
			name:           "会话存在但用户已不存在",
			sessionToken:   "deleted_user_session",
			expectedStatus: http.StatusOK,
			expectedBody: map[string]interface{}{
				"username":  "Guest",
				"logged_in": false,
			},
		},
		{
			name:           "无会话",
			sessionToken:   "",
			expectedStatus: http.StatusOK,
			expectedBody: map[string]interface{}{
				"username":  "Guest",
				"logged_in": false,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 创建测试路由
			router := gin.New()
			router.GET("/me", GetMe)

			// 创建测试请求
			req, _ := http.NewRequest("GET", "/me", nil)
			if tt.sessionToken != "" {
				req.AddCookie(&http.Cookie{
					Name:  "session_token",
					Value: tt.sessionToken,
				})
			}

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
			assert.Equal(t, tt.expectedBody, response)
		})
	}
}

// review-2026-12-10: GetMe reuses IdentityMiddleware context without re-querying
// the sessions table for either admin or guest callers.
func TestGetMeReusesIdentityMiddlewareContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origSession := getMeSessionUUID
	origUser := getMeUserByUUID
	t.Cleanup(func() {
		getMeSessionUUID = origSession
		getMeUserByUUID = origUser
	})

	sessionQueries := 0
	getMeSessionUUID = func(string) (string, error) {
		sessionQueries++
		return "", errors.New("should not be called when IdentityMiddleware set role")
	}
	getMeUserByUUID = func(uuid string) (models.User, error) {
		if uuid == "ctx-admin-1" {
			return models.User{UUID: uuid, Username: "alice", TwoFactor: "enc"}, nil
		}
		return models.User{}, errors.New("not found")
	}

	// Admin context: 0 session queries, returns logged_in=true.
	rAdmin := gin.New()
	rAdmin.Use(func(c *gin.Context) {
		c.Set("role", api.RoleAdmin)
		c.Set("uuid", "ctx-admin-1")
		c.Next()
	})
	rAdmin.GET("/me", GetMe)
	wAdmin := httptest.NewRecorder()
	reqAdmin := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqAdmin.AddCookie(&http.Cookie{Name: "session_token", Value: "already-checked"})
	rAdmin.ServeHTTP(wAdmin, reqAdmin)
	if sessionQueries != 0 {
		t.Fatalf("expected 0 session queries when role set by middleware, got %d", sessionQueries)
	}
	var adminResp map[string]any
	assert.NoError(t, json.Unmarshal(wAdmin.Body.Bytes(), &adminResp))
	assert.Equal(t, true, adminResp["logged_in"])
	assert.Equal(t, "alice", adminResp["username"])

	// Guest context with stale cookie: 0 session queries, returns logged_in=false.
	rGuest := gin.New()
	rGuest.Use(func(c *gin.Context) {
		c.Set("role", api.RoleGuest)
		c.Next()
	})
	rGuest.GET("/me", GetMe)
	wGuest := httptest.NewRecorder()
	reqGuest := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqGuest.AddCookie(&http.Cookie{Name: "session_token", Value: "stale"})
	rGuest.ServeHTTP(wGuest, reqGuest)
	if sessionQueries != 0 {
		t.Fatalf("expected 0 session queries for guest with stale cookie, got %d", sessionQueries)
	}
	var guestResp map[string]any
	assert.NoError(t, json.Unmarshal(wGuest.Body.Bytes(), &guestResp))
	assert.Equal(t, false, guestResp["logged_in"])
}
