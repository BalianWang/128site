package application

import (
	"errors"

	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"
)

var (
	ErrInvalidEmail                 = errors.New("invalid email")
	ErrInvalidOrderItem             = productdomain.ErrPurchaseQuantityInvalid
	ErrInvalidOrderAmount           = errors.New("invalid order amount")
	ErrOrderCurrencyMismatch        = errors.New("order currency mismatch")
	ErrOrderNotFound                = resellercontract.ErrOrderNotFound
	ErrOrderCreateFailed            = errors.New("order create failed")
	ErrOrderFetchFailed             = errors.New("order fetch failed")
	ErrProductNotAvailable          = errors.New("product not available")
	ErrProductPurchaseNotAllowed    = errors.New("product purchase not allowed")
	ErrProductMaxPurchaseExceeded   = productdomain.ErrMaxPurchaseExceeded
	ErrProductMinPurchaseNotMet     = productdomain.ErrMinPurchaseNotMet
	ErrProductPriceInvalid          = productcontract.ErrProductPriceInvalid
	ErrProductSKURequired           = errors.New("product sku required")
	ErrProductSKUInvalid            = productcontract.ErrProductSKUInvalid
	ErrFulfillmentInvalid           = productcontract.ErrFulfillmentInvalid
	ErrOrderStatusInvalid           = errors.New("order status invalid")
	ErrOrderRefundExpired           = errors.New("order refund expired")
	ErrOrderCancelNotAllowed        = errors.New("order cancel not allowed")
	ErrExpireSweepPartialFailure    = errors.New("order expire sweep partial failure")
	ErrOrderUpdateFailed            = errors.New("order update failed")
	ErrGuestOrderNotFound           = errors.New("guest order not found")
	ErrGuestEmailRequired           = errors.New("guest email required")
	ErrGuestPasswordRequired        = errors.New("guest password required")
	ErrGuestPasswordTooShort        = errors.New("guest password too short")
	ErrRefundRecordCreateFailed     = errors.New("refund record create failed")
	ErrCardSecretInsufficient       = errors.New("card secret insufficient")
	ErrManualStockInsufficient      = errors.New("manual stock insufficient")
	ErrQueueUnavailable             = errors.New("queue unavailable")
	ErrResellerProductNotListed     = productcontract.ErrResellerProductNotListed
	ErrResellerCouponNotAllowed     = errors.New("reseller coupon not allowed")
	ErrResellerPriceBelowBase       = resellercontract.ErrPriceBelowBase
	ErrResellerMarkupExceeded       = resellercontract.ErrMarkupExceeded
	ErrResellerPricingModeInvalid   = resellercontract.ErrPricingModeInvalid
	ErrRechargeProductNotConfigured = errors.New("recharge product not configured")
	ErrRechargeCheckoutInvalid      = errors.New("recharge checkout invalid")
	ErrRechargeSKUUnsupported       = errors.New("recharge sku code unsupported")
	ErrRechargePlanMismatch         = errors.New("recharge sku plan mismatch")
	ErrRechargeSlotConflict         = errors.New("recharge pending slot conflict")
	// ErrRechargeOrderAlreadyPaid 新下单意图替代旧待付单时，发现旧单已支付或已进入后续履约态：
	// 不能再取消旧单，也不能重复创建新单；由上层映射为明确的已支付冲突提示。
	ErrRechargeOrderAlreadyPaid = errors.New("recharge pending order already paid")
	// ErrRechargeRecheckUnavailable 替代旧待付单前向支付网关查证失败（超时/未知状态/配置缺失）：
	// fail-closed 保留旧单，不释放卡密，也不重复开单；可由买家稍后重试。
	ErrRechargeRecheckUnavailable = errors.New("recharge supersede recheck unavailable")
	// errRechargeSupersedeRace 事务内发现并发新写入的同浏览器同联系方式待付单不在
	// 已核实的替代清单里：用于触发一次完整重读+重查，不直接对外暴露。
	errRechargeSupersedeRace    = errors.New("recharge supersede race")
	ErrRechargeTxAdapterMissing = errors.New("recharge transaction adapter missing")
	ErrRechargeTaskMissing      = errors.New("recharge task missing")
	ErrRechargeFrozen           = errors.New("recharge order frozen: purpose inconsistent")
	// ErrRechargeSessionRequired 下单未携带会话引用（session_ref）。
	ErrRechargeSessionRequired = errors.New("recharge session ref required")
	// ErrRechargeSessionUnusable 会话不可用：不存在、已过期、已消费、已绑定别的订单、
	// 或浏览器凭证 / 站点归属不一致；不区分"存在但不可用"与"不存在"，对外同一哨兵。
	ErrRechargeSessionUnusable = errors.New("recharge session unusable")
	// ErrRechargeUnavailable 站点币种不是 CNY，或按当前配置收不到钱（渠道停用/配置不全/
	// 金额超限/收款链路未装配）。目录、下单与发起支付必须同口径停卖（缺陷 N20）。
	ErrRechargeUnavailable = errors.New("recharge not collectable")
	// ErrRecheckInconclusive 关单前网关查证结论不明（超时 / 上游 5xx / 缺交易号等待核）：
	// fail-closed 不关单、不放预留卡，订单保持待付等待下一轮查证或人工复核。
	ErrRecheckInconclusive   = errors.New("recharge expiry recheck inconclusive")
	ErrOrderBizTypeImmutable = ordercontract.ErrOrderBizTypeImmutable
)
