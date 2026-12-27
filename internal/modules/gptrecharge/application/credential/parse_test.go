package credential_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	credential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// testJWT 构造一个不签名的测试 JWT：header/payload 用 base64url 编码，中段只带
// exp/iat。本端只解析 exp，不验签，因此签名段留空。
func testJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	claims := map[string]any{
		"exp": exp.Unix(),
		"iat": exp.Unix() - 60,
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return header + "." + body + "."
}

func TestParseSessionJSONAcceptsChatGPTShape(t *testing.T) {
	raw := `{"user":{"email":"Buyer@Example.com","id":"u-1","name":"Buyer"},"account":{"id":"acct-9"},"accessToken":"` +
		testJWT(t, time.Now().Add(time.Hour)) + `","sessionToken":"sess-abc","expires":"2026-12-27T00:00:00Z","otp":"123456"}`

	c, err := credential.ParseSessionJSON(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.Email != "buyer@example.com" {
		t.Fatalf("Email = %q, want %q", c.Email, "buyer@example.com")
	}
	if c.AccountID != "acct-9" {
		t.Fatalf("AccountID = %q", c.AccountID)
	}
	if c.SessionToken != "sess-abc" {
		t.Fatalf("SessionToken = %q", c.SessionToken)
	}
	if c.AccessToken == "" {
		t.Fatal("AccessToken 未读取")
	}
	// 其余字段（user.id、name、expires、otp）必须全部丢弃，凭据只保留四个字段。
	if strings.Contains(raw, "otp") && c.SessionToken == "123456" {
		t.Fatal("会话吞入了计划外字段")
	}
}

func TestParseSessionJSONAcceptsSessionFallbackField(t *testing.T) {
	raw := `{"user":{"email":"a@b.com"},"account":{"id":"acct-1"},"accessToken":"x","session":"sess-fallback"}`
	c, err := credential.ParseSessionJSON(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.SessionToken != "sess-fallback" {
		t.Fatalf("SessionToken = %q, want fallback session", c.SessionToken)
	}
}

func TestParseSessionJSONRejects(t *testing.T) {
	valid := testJWT(t, time.Now().Add(time.Hour))
	cases := map[string]struct {
		raw  string
		want error
	}{
		"畸形 JSON": {`{"user":`, gptcontract.ErrSessionMalformed},
		"缺 account.id": {
			`{"user":{"email":"a@b.com"},"accessToken":"x"}`,
			gptcontract.ErrSessionMissingField,
		},
		"缺 user.email": {
			`{"account":{"id":"a"},"accessToken":"x","sessionToken":"s"}`,
			gptcontract.ErrSessionMissingField,
		},
		"空 sessionToken": {
			`{"user":{"email":"a@b.com"},"account":{"id":"a"},"accessToken":"` + valid + `","sessionToken":""}`,
			gptcontract.ErrSessionTokenMissing,
		},
		"邮箱非法": {
			`{"user":{"email":"not-an-email"},"account":{"id":"a"},"accessToken":"x","sessionToken":"s"}`,
			gptcontract.ErrSessionEmailInvalid,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := credential.ParseSessionJSON(tc.raw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("errors.Is(err, %v) = false, err = %v", tc.want, err)
			}
		})
	}
}

func TestParseMissingFieldCarriesFieldName(t *testing.T) {
	_, err := credential.ParseSessionJSON(`{"user":{"email":"a@b.com"},"accessToken":"x"}`)
	if !errors.Is(err, gptcontract.ErrSessionMissingField) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "account.id") {
		t.Fatalf("错误串未带字段名: %v", err)
	}
}

func TestValidateCredentialRejectsExpiredAccessToken(t *testing.T) {
	now := time.Now()
	fresh := gptcontract.Credential{
		Email:        "buyer@example.com",
		AccountID:    "acct-9",
		AccessToken:  testJWT(t, now.Add(time.Hour)),
		SessionToken: "sess-abc",
	}
	if err := credential.ValidateCredential(fresh, now); err != nil {
		t.Fatalf("未过期凭据应通过: %v", err)
	}

	expired := gptcontract.Credential{
		Email:        "buyer@example.com",
		AccountID:    "acct-9",
		AccessToken:  testJWT(t, now.Add(-time.Hour)),
		SessionToken: "sess-abc",
	}
	if err := credential.ValidateCredential(expired, now); !errors.Is(err, gptcontract.ErrSessionAccessTokenExpired) {
		t.Fatalf("errors.Is(err, ErrSessionAccessTokenExpired) = false, err = %v", err)
	}

	noSession := gptcontract.Credential{
		Email:        "buyer@example.com",
		AccountID:    "acct-9",
		AccessToken:  testJWT(t, now.Add(time.Hour)),
		SessionToken: "",
	}
	if err := credential.ValidateCredential(noSession, now); !errors.Is(err, gptcontract.ErrSessionTokenMissing) {
		t.Fatalf("errors.Is(err, ErrSessionTokenMissing) = false, err = %v", err)
	}

	malformed := gptcontract.Credential{
		Email:        "buyer@example.com",
		AccountID:    "acct-9",
		AccessToken:  "not-a-jwt",
		SessionToken: "sess-abc",
	}
	if err := credential.ValidateCredential(malformed, now); !errors.Is(err, gptcontract.ErrSessionMalformed) {
		t.Fatalf("errors.Is(err, ErrSessionMalformed) = false, err = %v", err)
	}
}

func TestMaskEmail(t *testing.T) {
	if got := credential.MaskEmail("buyer@example.com"); got != "b***@e***.com" {
		t.Fatalf("got %q", got)
	}
	// 不回显完整邮箱：掩码结果不得包含原本地部分或完整域名。
	masked := credential.MaskEmail("buyer@example.com")
	if strings.Contains(masked, "buyer") {
		t.Fatalf("掩码回显了完整本地部分: %q", masked)
	}
	if strings.Contains(masked, "example.com") {
		t.Fatalf("掩码回显了完整域名: %q", masked)
	}
	if got := credential.MaskEmail("Buyer@Example.com"); got != "B***@E***.com" {
		t.Fatalf("got %q", got)
	}
}

func TestMaskEmailInvalidInput(t *testing.T) {
	if got := credential.MaskEmail("not-an-email"); got != "***" {
		t.Fatalf("got %q", got)
	}
}

// 安全断言：解析失败的错误串不得回显原始会话 JSON 或 token 原文。
func TestParseErrorDoesNotLeakRawSession(t *testing.T) {
	raw := `{"user":{"email":"secret@example.com"},"accessToken":"leak-access-token","sessionToken":"leak-session-token"}`
	_, err := credential.ParseSessionJSON(raw)
	if err == nil {
		t.Fatal("非法输入应返回错误")
	}
	msg := err.Error()
	if strings.Contains(msg, "leak-access-token") || strings.Contains(msg, "leak-session-token") {
		t.Fatalf("错误串泄露了凭据原文: %v", msg)
	}
}
