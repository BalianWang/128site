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
)

// CheckoutRequest 是校验归一化后的专用下单请求。
type CheckoutRequest struct {
	SiteID        string
	SKU           string
	Contact       string
	BrowserDigest string
	RequestKey    string
	PendingSlot   string
}

// Prepare 校验并归一化充值下单请求，计算未付占位摘要。
// 联系方式只做非空校验；加密保存与归属校验归后续任务。
func Prepare(input gptcontract.CheckoutInput) (CheckoutRequest, error) {
	siteID := strings.TrimSpace(input.SiteID)
	browserDigest := strings.TrimSpace(input.BrowserDigest)
	requestKey := strings.TrimSpace(input.RequestKey)
	contact := strings.TrimSpace(input.Contact)
	if siteID == "" || browserDigest == "" || requestKey == "" || contact == "" {
		return CheckoutRequest{}, ErrCheckoutInvalid
	}
	sku, ok := gptcontract.NormalizeSKUCode(input.SKU)
	if !ok {
		return CheckoutRequest{}, ErrCheckoutSKUUnsupported
	}
	return CheckoutRequest{
		SiteID:        siteID,
		SKU:           sku,
		Contact:       contact,
		BrowserDigest: browserDigest,
		RequestKey:    requestKey,
		PendingSlot:   gptcontract.PendingSlotDigest(siteID, browserDigest, sku),
	}, nil
}
