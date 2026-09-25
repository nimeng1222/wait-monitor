package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/secretstore"
)

func setupMessageSenderAdminTest(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if flags.DatabaseFile == "" {
		flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	}
	db := dbcore.GetDBInstance()
	if db == nil {
		t.Fatal("database not initialized")
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM message_sender_providers")
		db.Exec("DELETE FROM notification_routes")
	})
	// config 与 dbcore 共用同一个库：messageSender 的凭据解密需要 secretstore 密钥。
	t.Setenv("WAIT_SECRET_KEY_FILE", filepath.Join(t.TempDir(), "secret.key"))
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")
}

func routerWithHandler(method, path string, handler gin.HandlerFunc, body any) *httptest.ResponseRecorder {
	router := gin.New()
	router.Handle(method, path, handler)
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func decodeEnvelope(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload struct {
		Status string         `json:"status"`
		Data   map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode envelope %q: %v", w.Body.String(), err)
	}
	return payload.Data
}

func TestSetMessageSenderProviderEncryptsSecrets(t *testing.T) {
	setupMessageSenderAdminTest(t)
	const secret = "123456:super-secret-bot-token"

	w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name:     "telegram",
		Addition: `{"bot_token":"` + secret + `","chat_id":"-100"}`,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	stored, err := database.GetMessageSenderConfigByName("telegram")
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if strings.Contains(stored.Addition, secret) {
		t.Fatalf("plaintext credential was stored: %s", stored.Addition)
	}
	if !strings.Contains(stored.Addition, secretstore.CipherPrefix) {
		t.Fatalf("stored addition is not ciphertext: %s", stored.Addition)
	}
	if !strings.Contains(stored.Addition, `"chat_id":"-100"`) {
		t.Fatalf("non-sensitive field was encrypted: %s", stored.Addition)
	}

	// 读取接口必须脱敏，绝不明文回显。
	getRecorder := routerWithHandler(http.MethodGet, "/api/admin/settings/message-sender", func(c *gin.Context) {
		c.Request.URL.RawQuery = "provider=telegram"
		GetMessageSenderProvider(c)
	}, nil)
	if getRecorder.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", getRecorder.Code, getRecorder.Body.String())
	}
	if strings.Contains(getRecorder.Body.String(), secret) {
		t.Fatalf("API echoed the plaintext credential: %s", getRecorder.Body.String())
	}
	data := decodeEnvelope(t, getRecorder)
	addition, _ := data["addition"].(string)
	if !strings.Contains(addition, messageSender.MaskedSecretValue) {
		t.Fatalf("sensitive field was not masked: %s", addition)
	}
	if configured, _ := data["secrets_configured"].(bool); !configured {
		t.Fatal("secrets_configured = false, want true")
	}
}

// R3 回归：webhook URL 内嵌 token（名称启发式漏掉 "url"），必须经 provider
// 凭据元数据被加密、脱敏，且掩码编辑兼容保留旧值。
func TestSetMessageSenderProviderEncryptsDeclaredCredentialFields(t *testing.T) {
	setupMessageSenderAdminTest(t)
	const webhookSecret = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=super-secret-token"
	const authHeader = `{"Authorization":"Bearer super-secret-token"}`

	if w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name:     "webhook",
		Addition: `{"url":"` + webhookSecret + `","headers":"` + strings.ReplaceAll(authHeader, `"`, `\"`) + `","method":"POST"}`,
	}); w.Code != http.StatusOK {
		t.Fatalf("save status = %d: %s", w.Code, w.Body.String())
	}

	stored, err := database.GetMessageSenderConfigByName("webhook")
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if strings.Contains(stored.Addition, "super-secret-token") {
		t.Fatalf("declared credential stored in plaintext: %s", stored.Addition)
	}
	if !strings.Contains(stored.Addition, secretstore.CipherPrefix) {
		t.Fatalf("declared credential is not ciphertext: %s", stored.Addition)
	}
	if !strings.Contains(stored.Addition, `"method":"POST"`) {
		t.Fatalf("non-credential field was encrypted: %s", stored.Addition)
	}

	// GET 脱敏：url/headers 都被掩码，并出现在 masked_fields 里。
	getRecorder := routerWithHandler(http.MethodGet, "/api/admin/settings/message-sender", func(c *gin.Context) {
		c.Request.URL.RawQuery = "provider=webhook"
		GetMessageSenderProvider(c)
	}, nil)
	if getRecorder.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", getRecorder.Code, getRecorder.Body.String())
	}
	if strings.Contains(getRecorder.Body.String(), "super-secret-token") {
		t.Fatalf("API echoed the webhook credential: %s", getRecorder.Body.String())
	}
	data := decodeEnvelope(t, getRecorder)
	addition, _ := data["addition"].(string)
	if strings.Count(addition, messageSender.MaskedSecretValue) != 2 {
		t.Fatalf("url/headers not both masked: %s", addition)
	}
	maskedFields, ok := data["masked_fields"].([]any)
	if !ok || len(maskedFields) != 2 {
		t.Fatalf("masked_fields = %#v, want [headers url]", data["masked_fields"])
	}

	// 掩码编辑兼容：前端原样回传掩码，凭据不能丢。
	if w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name:     "webhook",
		Addition: `{"url":"` + messageSender.MaskedSecretValue + `","headers":"` + messageSender.MaskedSecretValue + `","method":"POST"}`,
	}); w.Code != http.StatusOK {
		t.Fatalf("masked save status = %d: %s", w.Code, w.Body.String())
	}
	stored, err = database.GetMessageSenderConfigByName("webhook")
	if err != nil {
		t.Fatalf("read stored config after masked save: %v", err)
	}
	if strings.Contains(stored.Addition, messageSender.MaskedSecretValue) {
		t.Fatalf("mask sentinel persisted: %s", stored.Addition)
	}
	decoded, err := messageSender.DecryptSensitiveFields("webhook", stored.Addition)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !strings.Contains(decoded, "super-secret-token") {
		t.Fatalf("credential lost through masked edit: %s", decoded)
	}
}

func TestSetMessageSenderProviderRejectsUnknownProvider(t *testing.T) {
	setupMessageSenderAdminTest(t)
	w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name: "not-a-provider", Addition: "{}",
	})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

func TestSetMessageSenderProviderKeepsMaskedCredential(t *testing.T) {
	setupMessageSenderAdminTest(t)
	const secret = "keep-me-secret"
	// 先保存真实凭据。
	if w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name: "telegram", Addition: `{"bot_token":"` + secret + `","chat_id":"-100"}`,
	}); w.Code != http.StatusOK {
		t.Fatalf("initial save status = %d: %s", w.Code, w.Body.String())
	}
	// 前端把掩码原样回传：必须保留旧值，而不是把掩码当密码落库。
	w := routerWithHandler(http.MethodPost, "/api/admin/settings/message-sender", SetMessageSenderProvider, models.MessageSenderProvider{
		Name: "telegram", Addition: `{"bot_token":"` + messageSender.MaskedSecretValue + `","chat_id":"-100"}`,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("masked save status = %d: %s", w.Code, w.Body.String())
	}
	stored, err := database.GetMessageSenderConfigByName("telegram")
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if strings.Contains(stored.Addition, messageSender.MaskedSecretValue) {
		t.Fatalf("mask sentinel was stored: %s", stored.Addition)
	}
	// 解密后应拿回原始凭据。
	decoded, err := messageSender.DecryptSensitiveFields("telegram", stored.Addition)
	if err != nil {
		t.Fatalf("decrypt stored addition: %v", err)
	}
	if !strings.Contains(decoded, secret) {
		t.Fatalf("stored credential was replaced by the mask: %s", decoded)
	}
}
