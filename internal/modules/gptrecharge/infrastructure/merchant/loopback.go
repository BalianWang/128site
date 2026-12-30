package merchant

import (
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// newLoopbackClient 是仅用于本地 Mock Worker 契约测试的包内构造器：
// 只接受带显式端口的 http://127.0.0.1:<port> 与 http://localhost:<port>，
// 以及固定的 /api/v1 业务前缀；不接受 HTTPS、公网地址、仿冒主机名、userinfo
// 或其他路径前缀。
//
// 生产代码一律使用 NewClient（强制 HTTPS）；本构造器不会被 wire 装配引用，
// 超时、禁重定向、API Key 头、请求体不可重放、信封与错误分类等行为与
// newClient 完全一致（共用 buildClient）。
func newLoopbackClient(cfg Config) (*Client, error) {
	parsed, err := parseClientBaseURL(cfg)
	if err != nil {
		return nil, err
	}
	if !isAllowedLoopbackHTTP(parsed) {
		return nil, gptcontract.ErrMerchantNotConfigured
	}
	return buildClient(parsed, cfg), nil
}
