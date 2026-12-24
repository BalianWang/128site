// Package csrf 提供充值匿名会话的 CSRF 令牌派生与校验常量。
// 令牌由访问凭据摘要经服务端密钥 HMAC 派生，同一浏览器会话稳定；不落库、不进日志。
package csrf

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// TokenHeader 是浏览器回带 CSRF 令牌的请求头。令牌经签发响应体下发，
// 不落 Cookie，故不存在 Cookie 名常量。
const (
	TokenHeader = "X-CSRF-Token"
)

// Issue 由访问凭据摘要派生 CSRF 令牌。
func Issue(secret, digest string) string {
	mac := hmac.New(sha256.New, []byte(strings.TrimSpace(secret)))
	mac.Write([]byte(strings.TrimSpace(digest)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Equal 恒定时间比较令牌。
func Equal(provided, expected string) bool {
	return hmac.Equal([]byte(strings.TrimSpace(provided)), []byte(expected))
}
