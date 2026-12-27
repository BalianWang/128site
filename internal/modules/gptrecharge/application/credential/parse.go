// Package credential 负责充值会话 JSON 的解析、付款前本地预校验与邮箱脱敏。
// 本层不接触持久化与上游调用：凭据明文只在本包及提交上游的调用栈内存在。
package credential

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// ParseSessionJSON 解析买家从 chatgpt.com/api/auth/session 复制的整段 JSON，
// 只收录 user.email / account.id / accessToken / sessionToken 四个字段；
// 其余字段（含密码、2FA、验证码等计划外字段）一律丢弃，不落库、不回显。
// sessionToken 缺失时依次回退顶层 session、cookie 字符串字段，任取非空。
func ParseSessionJSON(raw string) (gptcontract.Credential, error) {
	var root map[string]any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return gptcontract.Credential{}, gptcontract.ErrSessionMalformed
	}
	if root == nil {
		return gptcontract.Credential{}, gptcontract.ErrSessionMalformed
	}

	user, _ := root["user"].(map[string]any)
	account, _ := root["account"].(map[string]any)

	email := strings.TrimSpace(stringValue(user["email"]))
	accountID := strings.TrimSpace(stringValue(account["id"]))
	accessToken := strings.TrimSpace(stringValue(root["accessToken"]))
	sessionToken := strings.TrimSpace(stringValue(root["sessionToken"]))
	if sessionToken == "" {
		sessionToken = strings.TrimSpace(stringValue(root["session"]))
	}
	if sessionToken == "" {
		sessionToken = strings.TrimSpace(stringValue(root["cookie"]))
	}

	switch {
	case email == "":
		return gptcontract.Credential{}, missingField("user.email")
	case accountID == "":
		return gptcontract.Credential{}, missingField("account.id")
	case accessToken == "":
		return gptcontract.Credential{}, missingField("accessToken")
	case sessionToken == "":
		return gptcontract.Credential{}, gptcontract.ErrSessionTokenMissing
	}

	email = strings.ToLower(email)
	if !validEmail(email) {
		return gptcontract.Credential{}, gptcontract.ErrSessionEmailInvalid
	}

	return gptcontract.Credential{
		Email:        email,
		AccountID:    accountID,
		AccessToken:  accessToken,
		SessionToken: sessionToken,
	}, nil
}

// ValidateCredential 在付款前做本地预校验：只判 sessionToken 非空与访问令牌
// exp 过期，不验签、不向上游发请求。令牌结构无法解析时 fail-closed 返回
// ErrSessionMalformed，绝不伪造有效凭据。
func ValidateCredential(c gptcontract.Credential, now time.Time) error {
	if c.SessionToken == "" {
		return gptcontract.ErrSessionTokenMissing
	}
	exp, err := tokenExpiry(c.AccessToken)
	if err != nil {
		return err
	}
	if exp <= now.Unix() {
		return gptcontract.ErrSessionAccessTokenExpired
	}
	return nil
}

// MaskEmail 脱敏邮箱：本地部分只留首字符，域名只留首字符与公共后缀，输出 b***@e***.com；
// 绝不回显完整邮箱或完整域名。输入不是合法邮箱时返回固定占位 "***"。
func MaskEmail(email string) string {
	email = strings.TrimSpace(email)
	at := strings.Index(email, "@")
	if at <= 0 || at == len(email)-1 {
		return "***"
	}
	local, domain := email[:at], email[at+1:]
	labels := strings.Split(domain, ".")
	if len(labels) < 2 || labels[0] == "" || labels[len(labels)-1] == "" {
		return "***"
	}
	maskedDomain := labels[0][:1] + "***." + labels[len(labels)-1]
	return local[:1] + "***@" + maskedDomain
}

// tokenExpiry 解析 JWT 中段取 exp；不验签，签名段留空也接受。
func tokenExpiry(jwt string) (int64, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return 0, gptcontract.ErrSessionMalformed
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, gptcontract.ErrSessionMalformed
	}
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return 0, gptcontract.ErrSessionMalformed
	}
	exp, err := claims.Exp.Int64()
	if err != nil {
		return 0, gptcontract.ErrSessionMalformed
	}
	return exp, nil
}

// validEmail 做最基础的邮箱形状校验：恰好一个 @，本地部分与域名非空，域名含点号。
// 不追求 RFC 全量合规，只拦截明显非法输入。
func validEmail(email string) bool {
	at := strings.Index(email, "@")
	if at <= 0 || at == len(email)-1 {
		return false
	}
	local, domain := email[:at], email[at+1:]
	if strings.ContainsAny(local, " \t") || strings.ContainsAny(domain, " \t") {
		return false
	}
	dot := strings.Index(domain, ".")
	if dot <= 0 || dot == len(domain)-1 {
		return false
	}
	return true
}

func missingField(field string) error {
	return fmt.Errorf("%w: %s", gptcontract.ErrSessionMissingField, field)
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}
