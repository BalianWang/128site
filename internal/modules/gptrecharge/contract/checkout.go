package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// CheckoutInput 专用充值下单输入。SiteID 为服务端解析的站点标识；
// SKU 为套餐编码（PLUS/PRO5/PRO20/PRO50）；SKUID 为套餐数值 ID（可选，
// 服务端须解析为本商户商品下同一 SKU 的编码后再走白名单校验）；Contact 为买家
// 联系方式，加密保存归后续任务，本层只做非空校验。
type CheckoutInput struct {
	SiteID        string
	SKU           string
	SKUID         string
	Contact       string
	BrowserDigest string
	RequestKey    string
	// SessionRef 是买家会话提交后回执的随机引用；仅作为入参参与摘要派生，
	// 不落库、不进日志或事件。明文 ref 不离开传输层与下单用例的入参。
	SessionRef string
	// ClientIP 由传输层用可信代理链解析出的客户端 IP（不接受请求体自报）：
	// 风控与支付都依赖它，缺失会让风控参数为空、支付直接拒绝。
	ClientIP string
}

// SupportedSKUCodes 首发固定的四个套餐编码，与卡密前缀一一对应。
var SupportedSKUCodes = map[string]struct{}{
	"PLUS":  {},
	"PRO5":  {},
	"PRO20": {},
	"PRO50": {},
}

// skuPlanCodes 首发套餐编码到上游 planType 的固定映射，与 SupportedSKUCodes 同口径。
var skuPlanCodes = map[string]string{
	"PLUS":  "plus",
	"PRO5":  "pro5",
	"PRO20": "pro20",
	"PRO50": "pro50",
}

// NormalizeSKUCode 归一化套餐编码并判断是否在首发允许集合内。
func NormalizeSKUCode(raw string) (string, bool) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	_, ok := SupportedSKUCodes[code]
	return code, ok
}

// PlanCodeFromSKU 归一化套餐编码并解析其归属套餐码（plus/pro5/pro20/pro50）；
// 不在首发允许集合内返回 ok=false。纯元数据映射，不读卡密。
func PlanCodeFromSKU(raw string) (string, bool) {
	code, ok := NormalizeSKUCode(raw)
	if !ok {
		return "", false
	}
	plan, ok := skuPlanCodes[code]
	return plan, ok
}

// MatchSKUPlan 校验套餐编码与卡密前缀同属一个套餐，命中时返回套餐码。
// 归一化复用既有 NormalizeSKUCode（编码）与 PlanCodeFromCardKey（卡密前缀）口径，
// 不在契约层自造第二套归一化。
func MatchSKUPlan(skuCode, cardKey string) (string, bool) {
	plan, ok := PlanCodeFromSKU(skuCode)
	if !ok {
		return "", false
	}
	if PlanCodeFromCardKey(cardKey) != plan {
		return "", false
	}
	return plan, true
}

// PendingSlotDigest 由站点、浏览器凭证摘要与套餐编码计算未付占位摘要。
// 同一站点、同一浏览器、同一套餐只允许存在一张未付单；付款或关单后清空。
func PendingSlotDigest(siteID, browserDigest, skuCode string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{siteID, browserDigest, skuCode}, "|")))
	return hex.EncodeToString(sum[:])
}
