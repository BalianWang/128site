package contract

import "errors"

// 会话解析与本地预校验错误哨兵。错误串只含受控类别与字段名，绝不拼接会话原文、
// accessToken 或 sessionToken 原文。
var (
	// ErrSessionMalformed 会话 JSON 不是合法对象，或访问令牌结构无法解析。
	ErrSessionMalformed = errors.New("recharge session malformed")
	// ErrSessionMissingField 会话缺少必需字段；外层错误按 %w 包裹并带字段名。
	ErrSessionMissingField = errors.New("recharge session missing field")
	// ErrSessionAccessTokenExpired 访问令牌的 exp 已过本地当前时间（本端不验签，仅判过期）。
	ErrSessionAccessTokenExpired = errors.New("recharge session access token expired")
	// ErrSessionEmailInvalid 会话邮箱格式非法。
	ErrSessionEmailInvalid = errors.New("recharge session email invalid")
	// ErrSessionTokenMissing 会话令牌（sessionToken / session / cookie）为空。
	ErrSessionTokenMissing = errors.New("recharge session token missing")
)

// Credential 是跨包唯一的充值凭据值类型：任何包只认这一个定义，不得另建同名或同义类型。
// 只收录会话四个字段，其余上游字段一律丢弃；明文凭据只在提交上游的调用栈内存在，
// 不进日志、错误串、URL 与持久化存储。
type Credential struct {
	Email        string
	AccountID    string
	AccessToken  string
	SessionToken string
}
