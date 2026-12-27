package application

import (
	"errors"
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

var (
	// ErrCheckoutInvalid 下单输入缺少必填字段或联系方式非法。
	ErrCheckoutInvalid = errors.New("recharge checkout invalid")
	// ErrCheckoutSKUUnsupported 套餐编码不在首发允许集合内。
	ErrCheckoutSKUUnsupported = errors.New("recharge sku code unsupported")
	// ErrSKUPlanMismatch 套餐编码无法解析到首发套餐（内部套餐映射口径不一致）。
	// 纯元数据校验，不读卡密；文案不含任何卡密片段。
	ErrSKUPlanMismatch = errors.New("recharge sku plan mismatch")
)

// CheckoutRequest 是校验归一化后的专用下单请求。
// PendingSlot 不由本层填充：未付占位摘要必须按"事务内解析出的真实套餐编码"计算，
// 否则数值 ID 入参会先以空编码算槽、回放时才重算，同一浏览器按 ID 重试永远对不上
// 原单（缺陷 23）。占位只用于未付单互斥，不是请求身份。
type CheckoutRequest struct {
	SiteID        string
	SKU           string
	SKUID         string
	Contact       string
	BrowserDigest string
	RequestKey    string
	// SessionRef 是买家会话回执引用；明文不参与回放身份比对，只在下单事务内
	// 派生摘要定位会话行。
	SessionRef  string
	PendingSlot string
}

// Prepare 校验并归一化充值下单请求。
// 联系方式只做非空校验；加密保存与归属校验归后续任务。
// 套餐身份口径以编码为准：SKU 为编码时先归一化并过白名单；SKUID 为数值 ID 时
// 留待订单服务在事务内解析为本商户商品下同一 SKU 的编码，不在本纯函数层查库。
func Prepare(input gptcontract.CheckoutInput) (CheckoutRequest, error) {
	siteID := strings.TrimSpace(input.SiteID)
	browserDigest := strings.TrimSpace(input.BrowserDigest)
	requestKey := strings.TrimSpace(input.RequestKey)
	contact := strings.TrimSpace(input.Contact)
	sessionRef := strings.TrimSpace(input.SessionRef)
	if siteID == "" || browserDigest == "" || requestKey == "" || contact == "" {
		return CheckoutRequest{}, ErrCheckoutInvalid
	}

	code := strings.TrimSpace(input.SKU)
	idRaw := strings.TrimSpace(input.SKUID)
	if code == "" && idRaw == "" {
		return CheckoutRequest{}, ErrCheckoutInvalid
	}

	normalizedCode := ""
	if code != "" {
		normalized, ok := gptcontract.NormalizeSKUCode(code)
		if !ok {
			return CheckoutRequest{}, ErrCheckoutSKUUnsupported
		}
		// 元数据一致性：归一化后的套餐编码必须能解析到首发套餐码（不读卡密）。
		if _, ok := gptcontract.PlanCodeFromSKU(normalized); !ok {
			return CheckoutRequest{}, ErrSKUPlanMismatch
		}
		normalizedCode = normalized
	}

	return CheckoutRequest{
		SiteID:        siteID,
		SKU:           normalizedCode,
		SKUID:         idRaw,
		Contact:       contact,
		BrowserDigest: browserDigest,
		RequestKey:    requestKey,
		SessionRef:    sessionRef,
	}, nil
}
