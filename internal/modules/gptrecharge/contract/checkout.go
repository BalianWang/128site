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

// TestSKUCode 是内部测试通道专用套餐编码（不进入公开目录/价格/库存聚合），
// 与真实四档隔离；测试通道的就绪判定、卡前缀与路由均以该常量为唯一口径。
const TestSKUCode = "MOCK001"

// TestPlanCode 是测试套餐在商户侧的归属 plan 编码。
const TestPlanCode = "mock001"

// SupportedSKUCodes 首发固定的四个套餐编码，与卡密前缀一一对应；
// MOCK001 为内部测试 SKU，仅在测试通道显式就绪且账号/配额满足时可下单，
// 不属于真实在售套餐（不改变 PLUS/PRO5/PRO20/PRO50 的价格、库存与履约语义）。
var SupportedSKUCodes = map[string]struct{}{
	"PLUS":      {},
	"PRO5":      {},
	"PRO20":     {},
	"PRO50":     {},
	TestSKUCode: {},
}

// skuPlanCodes 首发套餐编码到上游 planType 的固定映射，与 SupportedSKUCodes 同口径。
var skuPlanCodes = map[string]string{
	"PLUS":      "plus",
	"PRO5":      "pro5",
	"PRO20":     "pro20",
	"PRO50":     "pro50",
	TestSKUCode: TestPlanCode,
}

// NormalizeSKUCode 归一化套餐编码并判断是否在首发允许集合内。
func NormalizeSKUCode(raw string) (string, bool) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	_, ok := SupportedSKUCodes[code]
	return code, ok
}

// PlanCodeFromSKU 归一化套餐编码并解析其归属套餐码（plus/pro5/pro20/pro50/mock001）；
// 不在允许集合内返回 ok=false。纯元数据映射，不读卡密。
func PlanCodeFromSKU(raw string) (string, bool) {
	code, ok := NormalizeSKUCode(raw)
	if !ok {
		return "", false
	}
	plan, ok := skuPlanCodes[code]
	return plan, ok
}

// SKUCodeForPlan 是 PlanCodeFromSKU 的反向映射：按归属套餐码（大小写/空白不敏感）
// 解析套餐编码。未知 plan 返回 ok=false。
func SKUCodeForPlan(planCode string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(planCode))
	for skuCode, plan := range skuPlanCodes {
		if plan == normalized {
			return skuCode, true
		}
	}
	return "", false
}

// IsInternalTestSKU 判断归一化后的编码是否为内部测试 SKU（MOCK001）。
// 未知编码与空串均返回 false：它首先不是受支持的套餐，更不是测试套餐。
func IsInternalTestSKU(raw string) bool {
	code, ok := NormalizeSKUCode(raw)
	return ok && code == TestSKUCode
}

// IsPublicVisibleSKU 是公开目录/价格/库存聚合的唯一可见性谓词：
// 归一化成功且不是内部测试 SKU。MOCK001 即使处于活跃状态也不得出现在任何
// 面向买家的公开读模型中；真实四档的可见性不变。
func IsPublicVisibleSKU(raw string) bool {
	code, ok := NormalizeSKUCode(raw)
	return ok && code != TestSKUCode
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
