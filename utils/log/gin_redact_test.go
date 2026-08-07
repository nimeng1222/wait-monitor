package log

import (
	"net/url"
	"strings"
	"testing"
)

// review-2026-07-26 P2
//
// 访问日志原样打印 RawQuery，于是临时分享 token、OAuth 授权码、legacy client token
// 全都进了明文日志。日志的读取面（运维、采集、备份）通常比这些凭证本身宽得多。

func TestRedactQueryHidesSensitiveValues(t *testing.T) {
	cases := map[string]string{
		"temp_key=super-secret":         "temp_key",
		"code=oauth-authorization-code": "code",
		"state=csrf-state-value":        "state",
		"token=client-token":            "token",
		"api_key=panel-key":             "api_key",
		"access_token=bearer-value":     "access_token",
		"password=hunter2":              "password",
		"secret=shhh":                   "secret",
	}
	for raw, key := range cases {
		got := redactQuery(raw)
		if strings.Contains(got, strings.SplitN(raw, "=", 2)[1]) {
			t.Errorf("redactQuery(%q) leaked the value: %q", raw, got)
		}
		if !strings.Contains(got, key+"=REDACTED") {
			t.Errorf("redactQuery(%q) = %q, want %s=REDACTED", raw, got, key)
		}
	}
}

// 结构要保留：排障时仍然需要知道带了哪些参数。
func TestRedactQueryKeepsNonSensitiveValues(t *testing.T) {
	got := redactQuery("page=2&limit=50&keyword=nginx")
	values, err := url.ParseQuery(got)
	if err != nil {
		t.Fatalf("redacted query is not parsable: %v", err)
	}
	if values.Get("page") != "2" || values.Get("limit") != "50" || values.Get("keyword") != "nginx" {
		t.Errorf("non-sensitive values must survive, got %q", got)
	}
}

func TestRedactQueryMixedParameters(t *testing.T) {
	got := redactQuery("uuid=abc&temp_key=leak-me&page=1")
	if strings.Contains(got, "leak-me") {
		t.Fatalf("sensitive value leaked: %q", got)
	}
	values, _ := url.ParseQuery(got)
	if values.Get("uuid") != "abc" || values.Get("page") != "1" {
		t.Errorf("non-sensitive values must survive alongside redaction, got %q", got)
	}
}

// 解析失败必须整体打码，绝不能回退成"原样输出"。
func TestRedactQueryFailsClosedOnUnparsableInput(t *testing.T) {
	got := redactQuery("%zz=broken&temp_key=leak-me")
	if strings.Contains(got, "leak-me") {
		t.Fatalf("unparsable query must not fall back to the raw string: %q", got)
	}
}

// legacy client token 走的就是 ?Authorization=，大小写都要挡住。
func TestRedactQueryIsCaseInsensitive(t *testing.T) {
	for _, raw := range []string{"Authorization=leak-me", "authorization=leak-me", "AUTHORIZATION=leak-me", "Temp_Key=leak-me"} {
		if got := redactQuery(raw); strings.Contains(got, "leak-me") {
			t.Errorf("redactQuery(%q) leaked the value: %q", raw, got)
		}
	}
}

func TestRedactQueryEmpty(t *testing.T) {
	if got := redactQuery(""); got != "" {
		t.Errorf("redactQuery(\"\") = %q, want empty", got)
	}
}

// 多值参数的每一个值都要打码。
func TestRedactQueryRedactsEveryValueOfARepeatedKey(t *testing.T) {
	got := redactQuery("token=a&token=b")
	if strings.Contains(got, "=a") || strings.Contains(got, "=b") {
		t.Fatalf("all values of a repeated sensitive key must be redacted: %q", got)
	}
}
