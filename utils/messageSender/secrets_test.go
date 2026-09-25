package messageSender

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/wait/wait/database"
	"github.com/wait/wait/utils/secretstore"
)

func useSecretKeyFile(t *testing.T) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "secret.key")
	t.Setenv("WAIT_SECRET_KEY_FILE", keyFile)
	t.Setenv("WAIT_SECRET_ENCRYPTION_KEY", "")
}

func TestIsSensitiveField(t *testing.T) {
	sensitive := []string{"bot_token", "password", "apiKey", "client_secret", "TOKEN", "password"}
	for _, name := range sensitive {
		if !IsSensitiveField("telegram", name) {
			t.Errorf("IsSensitiveField(telegram, %q) = false, want true", name)
		}
	}
	for _, name := range []string{"endpoint", "chat_id", "host", "port", "sender", "receiver", "use_ssl"} {
		if IsSensitiveField("telegram", name) {
			t.Errorf("IsSensitiveField(telegram, %q) = true, want false", name)
		}
	}
	// R3: webhook/email 的凭据由 provider 元数据声明，名称启发式漏掉它们。
	for _, name := range []string{"url", "headers", "username", "api_url"} {
		if IsSensitiveField("telegram", name) {
			t.Errorf("IsSensitiveField(telegram, %q) = true, want false without declaration", name)
		}
	}
	if !IsSensitiveField("webhook", "url") || !IsSensitiveField("webhook", "headers") {
		t.Error("webhook url/headers not recognised as declared credentials")
	}
	if !IsSensitiveField("email", "username") {
		t.Error("email username not recognised as a declared credential")
	}
	if IsSensitiveField("webhook", "body") {
		t.Error("webhook body is not a credential")
	}
}

func TestEncryptSensitiveFieldsRoundTrip(t *testing.T) {
	useSecretKeyFile(t)
	original := `{"bot_token":"123456:abc","chat_id":"-100","endpoint":"https://api.telegram.org/bot"}`

	encrypted, changed, err := EncryptSensitiveFields("telegram", original)
	if err != nil {
		t.Fatalf("EncryptSensitiveFields: %v", err)
	}
	if !changed {
		t.Fatal("expected the document to change")
	}
	if strings.Contains(encrypted, "123456:abc") {
		t.Fatalf("plaintext credential survived encryption: %s", encrypted)
	}
	if !strings.Contains(encrypted, secretstore.CipherPrefix) {
		t.Fatalf("credential was not stored as ciphertext: %s", encrypted)
	}
	if !strings.Contains(encrypted, `"chat_id":"-100"`) {
		t.Fatalf("non-sensitive field was encrypted: %s", encrypted)
	}

	decoded, err := DecryptSensitiveFields("telegram", encrypted)
	if err != nil {
		t.Fatalf("DecryptSensitiveFields: %v", err)
	}
	if decoded != original {
		t.Fatalf("round trip mismatch:\n got %s\nwant %s", decoded, original)
	}

	// 幂等：再次加密不改动已是密文的文档。
	again, changed, err := EncryptSensitiveFields("telegram", encrypted)
	if err != nil || changed || again != encrypted {
		t.Fatalf("re-encryption changed the document: changed=%v err=%v", changed, err)
	}
}

func TestDecryptSensitiveFieldsReadsLegacyPlaintext(t *testing.T) {
	useSecretKeyFile(t)
	legacy := `{"bot_token":"123456:abc","chat_id":"-100"}`
	decoded, err := DecryptSensitiveFields("telegram", legacy)
	if err != nil {
		t.Fatalf("DecryptSensitiveFields: %v", err)
	}
	if decoded != legacy {
		t.Fatalf("legacy plaintext document was rewritten: %s", decoded)
	}
	plaintext, err := HasPlaintextSecrets("telegram", legacy)
	if err != nil || !plaintext {
		t.Fatalf("legacy document not detected as plaintext: plaintext=%v err=%v", plaintext, err)
	}
}

// R7 回归：解密失败必须明确报错。旧实现把解不开的密文原样返回，等于把密文
// 当凭据发送给 provider；现在必须报错，让该渠道不可用、回退继续。
func TestDecryptSensitiveFieldsReportsUndecryptableValue(t *testing.T) {
	useSecretKeyFile(t)
	setupRouterDB(t)
	t.Cleanup(func() { DropProviderInstance("telegram") })
	otherKey := filepath.Join(t.TempDir(), "other.key")
	t.Setenv("WAIT_SECRET_KEY_FILE", otherKey)
	foreign, _, err := EncryptSensitiveFields("telegram", `{"bot_token":"secret"}`)
	if err != nil {
		t.Fatalf("encrypt with other key: %v", err)
	}
	t.Setenv("WAIT_SECRET_KEY_FILE", filepath.Join(t.TempDir(), "secret.key"))

	decoded, err := DecryptSensitiveFields("telegram", foreign)
	if err == nil {
		t.Fatal("expected an explicit error for an undecryptable credential")
	}
	if !strings.Contains(err.Error(), "bot_token") {
		t.Fatalf("error does not name the field: %v", err)
	}
	if strings.Contains(decoded, "secret") {
		t.Fatalf("plaintext leaked into the returned document: %s", decoded)
	}
	if !strings.Contains(decoded, secretstore.CipherPrefix) {
		t.Fatalf("ciphertext was substituted into the document: %s", decoded)
	}

	// R7 回归：provider 实例在这种数据上必须加载失败，而不是注册一个会发送
	// 密文的实例。
	if err := RegisterProviderInstance("telegram", foreign); err == nil {
		t.Fatal("expected provider registration to fail on unreadable credentials")
	}
	if _, ok := ProviderInstance("telegram"); ok {
		t.Fatal("unreadable provider was registered anyway")
	}

	// 把这份用别的密钥加密的行写进库，回滚才会遇到它。
	if err := saveProviderRow(t, "telegram", foreign); err != nil {
		t.Fatalf("seed foreign row: %v", err)
	}

	// R7 回归：回滚遇到无法解密的数据必须报告失败。
	restored, err := RestoreProviderCredentialsPlaintext()
	if err == nil {
		t.Fatal("expected the rollback to report the undecryptable row")
	}
	if restored != 0 {
		t.Fatalf("rollback continued past the failure: %d rows restored", restored)
	}
}

func TestMaskSensitiveFields(t *testing.T) {
	useSecretKeyFile(t)
	document := `{"bot_token":"123456:abc","password":"hunter2","chat_id":"-100"}`
	masked, names, err := MaskSensitiveFields("telegram", document)
	if err != nil {
		t.Fatalf("MaskSensitiveFields: %v", err)
	}
	if strings.Contains(masked, "123456:abc") || strings.Contains(masked, "hunter2") {
		t.Fatalf("secrets leaked into the masked document: %s", masked)
	}
	if len(names) != 2 || names[0] != "bot_token" || names[1] != "password" {
		t.Fatalf("masked names = %v, want sorted [bot_token password]", names)
	}
	if !strings.Contains(masked, `"chat_id":"-100"`) {
		t.Fatalf("non-sensitive field was masked: %s", masked)
	}
}

func TestMergeMaskedSecretsKeepsStoredCredential(t *testing.T) {
	useSecretKeyFile(t)
	stored := `{"bot_token":"real-token","chat_id":"-100"}`
	incoming := `{"bot_token":"` + MaskedSecretValue + `","chat_id":"-200"}`
	merged, err := MergeMaskedSecrets(stored, incoming)
	if err != nil {
		t.Fatalf("MergeMaskedSecrets: %v", err)
	}
	if !strings.Contains(merged, "real-token") {
		t.Fatalf("stored credential was lost: %s", merged)
	}
	if strings.Contains(merged, MaskedSecretValue) {
		t.Fatalf("mask sentinel survived the merge: %s", merged)
	}
	if !strings.Contains(merged, `"chat_id":"-200"`) {
		t.Fatalf("edited non-sensitive field was dropped: %s", merged)
	}
}

func TestMergeMaskedSecretsWithoutStoredValueDropsSentinel(t *testing.T) {
	useSecretKeyFile(t)
	stored := `{"chat_id":"-100"}`
	incoming := `{"bot_token":"` + MaskedSecretValue + `"}`
	merged, err := MergeMaskedSecrets(stored, incoming)
	if err != nil {
		t.Fatalf("MergeMaskedSecrets: %v", err)
	}
	if strings.Contains(merged, "bot_token") {
		t.Fatalf("mask without a stored value became a credential: %s", merged)
	}
}

func TestHasConfiguredSecrets(t *testing.T) {
	useSecretKeyFile(t)
	withSecret, err := HasConfiguredSecrets("telegram", `{"bot_token":"abc"}`)
	if err != nil || !withSecret {
		t.Fatalf("configured secret not detected: %v %v", withSecret, err)
	}
	encrypted, _, err := EncryptSensitiveFields("telegram", `{"bot_token":"abc"}`)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	cipherOnly, err := HasConfiguredSecrets("telegram", encrypted)
	if err != nil || !cipherOnly {
		t.Fatalf("ciphertext not detected as configured: %v %v", cipherOnly, err)
	}
	plaintextLeft, err := HasPlaintextSecrets("telegram", encrypted)
	if err != nil || plaintextLeft {
		t.Fatalf("ciphertext reported as plaintext: %v %v", plaintextLeft, err)
	}
	none, err := HasConfiguredSecrets("telegram", `{"chat_id":"-100"}`)
	if err != nil || none {
		t.Fatalf("document without secrets reported configured: %v %v", none, err)
	}
}

func TestMigrateProviderCredentialsFromPlaintextDatabase(t *testing.T) {
	useSecretKeyFile(t)
	setupRouterDB(t)

	// 旧库形态：明文敏感字段。
	if err := saveProviderRow(t, "telegram", `{"bot_token":"123456:abc","chat_id":"-100"}`); err != nil {
		t.Fatalf("seed legacy provider row: %v", err)
	}
	if err := saveProviderRow(t, "email", `{"host":"smtp.example.com","username":"user","password":"pw"}`); err != nil {
		t.Fatalf("seed legacy provider row: %v", err)
	}

	migrated, err := MigrateProviderCredentials()
	if err != nil {
		t.Fatalf("MigrateProviderCredentials: %v", err)
	}
	if migrated != 2 {
		t.Fatalf("migrated rows = %d, want 2", migrated)
	}

	stored, err := database.GetMessageSenderConfigByName("telegram")
	if err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if strings.Contains(stored.Addition, "123456:abc") {
		t.Fatalf("plaintext credential survived migration: %s", stored.Addition)
	}
	if !strings.Contains(stored.Addition, secretstore.CipherPrefix) {
		t.Fatalf("migrated row is not ciphertext: %s", stored.Addition)
	}

	// 二次运行是幂等的。
	again, err := MigrateProviderCredentials()
	if err != nil {
		t.Fatalf("MigrateProviderCredentials rerun: %v", err)
	}
	if again != 0 {
		t.Fatalf("second migration migrated %d rows, want 0", again)
	}

	// 回滚：解密写回明文，供降级到旧版本使用。
	restored, err := RestoreProviderCredentialsPlaintext()
	if err != nil {
		t.Fatalf("RestoreProviderCredentialsPlaintext: %v", err)
	}
	if restored != 2 {
		t.Fatalf("restored rows = %d, want 2", restored)
	}
	after, err := database.GetMessageSenderConfigByName("telegram")
	if err != nil {
		t.Fatalf("read restored row: %v", err)
	}
	if after.Addition != `{"bot_token":"123456:abc","chat_id":"-100"}` {
		t.Fatalf("rollback did not restore the plaintext document: %s", after.Addition)
	}
	if plaintext, err := HasPlaintextSecrets("telegram", after.Addition); err != nil || !plaintext {
		t.Fatalf("rollback left the row encrypted: plaintext=%v err=%v", plaintext, err)
	}
}
