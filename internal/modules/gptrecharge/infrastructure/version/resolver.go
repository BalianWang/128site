package version

import (
	"errors"
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// ErrUnsupportedVersion 表示配置的易支付协议版本不在白名单内。
var ErrUnsupportedVersion = errors.New("unsupported epay version: must be v1 or v2")

// Resolver 按商户配置返回固定的易支付协议版本；首发单商户部署，版本由装配配置固定。
type Resolver struct {
	version string
}

// New 校验版本白名单并构造解析器；空值或未知版本返回 ErrUnsupportedVersion。
func New(version string) (*Resolver, error) {
	v := strings.ToLower(strings.TrimSpace(version))
	if !gptcontract.KnownRechargeVersion(v) {
		return nil, ErrUnsupportedVersion
	}
	return &Resolver{version: v}, nil
}

// RechargeMerchantVersion 实现 contract.RechargeVersionResolver；当前部署为单商户，
// 忽略商户标识，返回装配配置的固定版本。
func (r *Resolver) RechargeMerchantVersion(_ uint) (string, error) {
	if r == nil {
		return "", ErrUnsupportedVersion
	}
	return r.version, nil
}
