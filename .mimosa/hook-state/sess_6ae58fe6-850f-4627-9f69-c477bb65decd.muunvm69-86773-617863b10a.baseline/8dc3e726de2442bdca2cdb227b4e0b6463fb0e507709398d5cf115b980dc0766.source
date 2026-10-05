package messageSender

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/wait/wait/database"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/messageSender/factory"
	"github.com/wait/wait/utils/secretstore"
)

// MaskedSecretValue is returned by the admin API in place of a stored
// credential. The frontend echoes it back unchanged and the server keeps the
// stored value when it sees this sentinel, so a masked field is never written
// back as a literal password.
const MaskedSecretValue = "__masked__"

// sensitiveFieldMarkers matches provider configuration keys that hold
// credentials. The rule mirrors the frontend password-input heuristic so both
// ends agree on which fields are secrets. Providers whose credentials do not
// look like one of these (a webhook URL with an embedded token, an
// Authorization header) declare them through factory.CredentialFieldReporter.
var sensitiveFieldMarkers = []string{"secret", "token", "key", "password"}

// IsSensitiveField reports whether an addition key holds a credential for the
// named provider: declared metadata first, name heuristic as the fallback for
// providers that do not implement the interface.
func IsSensitiveField(provider, name string) bool {
	if provider != "" {
		lowered := strings.ToLower(name)
		for _, declared := range factory.CredentialFieldsFor(provider) {
			if strings.EqualFold(strings.TrimSpace(declared), name) {
				return true
			}
		}
		_ = lowered
	}
	lowered := strings.ToLower(name)
	for _, marker := range sensitiveFieldMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// EncryptSensitiveFields rewrites every sensitive top-level field of an
// addition JSON document with a secretstore ciphertext. It returns the encoded
// document, whether anything changed and an error only when encryption itself
// fails (in which case the plaintext document is returned untouched).
func EncryptSensitiveFields(provider, addition string) (string, bool, error) {
	fields, err := decodeAddition(addition)
	if err != nil {
		return addition, false, err
	}
	changed := false
	for name, value := range fields {
		if !IsSensitiveField(provider, name) {
			continue
		}
		text, ok := value.(string)
		if !ok || text == "" || strings.HasPrefix(text, secretstore.CipherPrefix) {
			continue
		}
		ciphertext, err := secretstore.Encrypt(text)
		if err != nil {
			return addition, false, err
		}
		fields[name] = ciphertext
		changed = true
	}
	if !changed {
		return addition, false, nil
	}
	encoded, err := encodeAddition(fields)
	if err != nil {
		return addition, false, err
	}
	return encoded, true, nil
}

// DecryptSensitiveFields is the read path for a stored addition document.
// Sensitive values carrying the cipher prefix are decrypted; plaintext legacy
// values pass through unchanged so pre-migration databases keep working.
//
// R7: a value that fails to decrypt is a hard error. Returning it silently
// would let the ciphertext itself be used as a credential, so callers must
// treat the channel as unavailable and fall back instead of sending.
func DecryptSensitiveFields(provider, addition string) (string, error) {
	fields, err := decodeAddition(addition)
	if err != nil {
		return addition, err
	}
	changed := false
	for name, value := range fields {
		text, ok := value.(string)
		if !ok || !strings.HasPrefix(text, secretstore.CipherPrefix) {
			continue
		}
		plaintext, err := secretstore.Decrypt(text)
		if err != nil {
			return addition, fmt.Errorf("credential field %q cannot be decrypted (wrong or lost key?): %w", name, err)
		}
		fields[name] = plaintext
		changed = true
	}
	if !changed {
		return addition, nil
	}
	encoded, err := encodeAddition(fields)
	if err != nil {
		return addition, err
	}
	return encoded, nil
}

// MaskSensitiveFields replaces every sensitive value with MaskedSecretValue.
// The returned names list is sorted so callers can render stable output.
func MaskSensitiveFields(provider, addition string) (masked string, names []string, err error) {
	fields, err := decodeAddition(addition)
	if err != nil {
		return addition, nil, err
	}
	for name, value := range fields {
		if !IsSensitiveField(provider, name) {
			continue
		}
		text, ok := value.(string)
		if !ok || text == "" {
			continue
		}
		fields[name] = MaskedSecretValue
		names = append(names, name)
	}
	sort.Strings(names)
	encoded, err := encodeAddition(fields)
	if err != nil {
		return addition, nil, err
	}
	return encoded, names, nil
}

// MergeMaskedSecrets overlays the incoming document onto the stored one. Any
// field still carrying the mask sentinel keeps its stored value, so a client
// that never touched the password input cannot blank out a live credential.
func MergeMaskedSecrets(storedAddition, incomingAddition string) (string, error) {
	stored, err := decodeAddition(storedAddition)
	if err != nil {
		return "", err
	}
	incoming, err := decodeAddition(incomingAddition)
	if err != nil {
		return "", err
	}
	for name, value := range incoming {
		text, ok := value.(string)
		if !ok || text != MaskedSecretValue {
			continue
		}
		if storedValue, exists := stored[name]; exists {
			// 前端未修改该字段：保留库中旧值，绝不明文落库掩码。
			incoming[name] = storedValue
			continue
		}
		// Nothing stored yet: treat the sentinel as "not provided".
		delete(incoming, name)
	}
	for name, value := range stored {
		if _, exists := incoming[name]; !exists {
			incoming[name] = value
		}
	}
	return encodeAddition(incoming)
}

// HasPlaintextSecrets reports whether any sensitive field still holds a value
// that is not ciphertext.
func HasPlaintextSecrets(provider, addition string) (bool, error) {
	fields, err := decodeAddition(addition)
	if err != nil {
		return false, err
	}
	for name, value := range fields {
		if !IsSensitiveField(provider, name) {
			continue
		}
		text, ok := value.(string)
		if ok && text != "" && !strings.HasPrefix(text, secretstore.CipherPrefix) {
			return true, nil
		}
	}
	return false, nil
}

// HasConfiguredSecrets reports whether any sensitive field holds a value,
// encrypted or plaintext. The admin API uses it so the UI can tell
// "credential stored" from "never configured" without echoing the value.
func HasConfiguredSecrets(provider, addition string) (bool, error) {
	fields, err := decodeAddition(addition)
	if err != nil {
		return false, err
	}
	for name, value := range fields {
		if !IsSensitiveField(provider, name) {
			continue
		}
		text, ok := value.(string)
		if ok && strings.TrimSpace(text) != "" {
			return true, nil
		}
	}
	return false, nil
}

// MigrateProviderCredentials re-encrypts every provider addition that still
// stores a plaintext sensitive field. It is idempotent, per-row transactional
// and safe to run on every startup: rows that fail (for example when the
// secret key is unavailable) are logged and left readable as plaintext.
func MigrateProviderCredentials() (int, error) {
	rows := database.GetAllMessageSenderConfigs()
	migrated := 0
	for _, row := range rows {
		plaintext, err := HasPlaintextSecrets(row.Name, row.Addition)
		if err != nil {
			log.Printf("message sender credential migration: provider %s has unreadable addition: %v", row.Name, err)
			continue
		}
		if !plaintext {
			continue
		}
		encoded, changed, err := EncryptSensitiveFields(row.Name, row.Addition)
		if err != nil {
			log.Printf("message sender credential migration: failed to encrypt provider %s: %v", row.Name, err)
			continue
		}
		if !changed {
			continue
		}
		if err := database.SaveMessageSenderConfig(&models.MessageSenderProvider{Name: row.Name, Addition: encoded}); err != nil {
			log.Printf("message sender credential migration: failed to save provider %s: %v", row.Name, err)
			continue
		}
		migrated++
	}
	return migrated, nil
}

// RestoreProviderCredentialsPlaintext decrypts every stored credential back
// into the addition document. It is the rollback step for downgrading to a
// binary that predates encrypted additions.
//
// R7: an undecryptable value aborts the rollback with an error — silently
// leaving mixed plaintext/ciphertext rows behind would hide a broken key from
// the operator performing the downgrade.
func RestoreProviderCredentialsPlaintext() (int, error) {
	rows := database.GetAllMessageSenderConfigs()
	restored := 0
	for _, row := range rows {
		if !strings.Contains(row.Addition, secretstore.CipherPrefix) {
			continue
		}
		decoded, err := DecryptSensitiveFields(row.Name, row.Addition)
		if err != nil {
			return restored, fmt.Errorf("rollback stopped at provider %s: %w", row.Name, err)
		}
		if decoded == row.Addition {
			continue
		}
		if err := database.SaveMessageSenderConfig(&models.MessageSenderProvider{Name: row.Name, Addition: decoded}); err != nil {
			return restored, err
		}
		restored++
	}
	return restored, nil
}

func decodeAddition(addition string) (map[string]any, error) {
	fields := map[string]any{}
	if strings.TrimSpace(addition) == "" {
		return fields, nil
	}
	if err := json.Unmarshal([]byte(addition), &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func encodeAddition(fields map[string]any) (string, error) {
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
