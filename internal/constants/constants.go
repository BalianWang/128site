package constants

// 订单状态常量
const (
	OrderStatusPendingPayment     = "pending_payment"
	OrderStatusPaid               = "paid"
	OrderStatusFulfilling         = "fulfilling"
	OrderStatusPartiallyDelivered = "partially_delivered"
	OrderStatusPartiallyRefunded  = "partially_refunded"
	OrderStatusDelivered          = "delivered"
	OrderStatusCompleted          = "completed"
	OrderStatusCanceled           = "canceled"
	OrderStatusRefunded           = "refunded"
)

// 订单取消来源常量：写入 orders.cancel_source，仅供后台排查与补偿统计，不向前台买家暴露。
const (
	OrderCancelSourceExpired = "expired"
	OrderCancelSourceBuyer   = "buyer"
	OrderCancelSourceAdmin   = "admin"
	OrderCancelSourceSystem  = "system"
)

// OrderEmailStatusPaidStockShortage 表示已取消订单迟到支付成功但库存不足时的买家邮件状态。
const OrderEmailStatusPaidStockShortage = "paid_stock_shortage"

// 订单退款常量

const (
	OrderRefundTypeManual   = "manual"
	OrderRefundTypeWallet   = "wallet"
	OrderRefundTypeRecharge = "recharge"
)

// 交付类型与状态常量
const (
	FulfillmentTypeAuto        = "auto"
	FulfillmentTypeManual      = "manual"
	FulfillmentTypeUpstream    = "upstream"
	FulfillmentTypeGPTRecharge = "gpt_recharge"
	FulfillmentStatusPending   = "pending"
	FulfillmentStatusDelivered = "delivered"
)

// 支付状态常量
const (
	PaymentStatusInitiated = "initiated"
	PaymentStatusPending   = "pending"
	PaymentStatusSuccess   = "success"
	PaymentStatusFailed    = "failed"
	PaymentStatusExpired   = "expired"
)

// 支付手续费策略常量。每笔支付在创建时保存快照，后续配置变化不会重解释历史记录。
const (
	PaymentFeePolicyNone                    = "none"
	PaymentFeePolicyMerchantAbsorbed        = "merchant_absorbed"
	PaymentFeePolicyCustomerSurcharge       = "customer_surcharge"
	PaymentFeePolicyLegacyCustomerSurcharge = "legacy_customer_surcharge"
)

// 支付异常标记常量，供后台审计迟到或重复成功的支付。
const (
	PaymentExceptionSupersededSucceeded    = "superseded_payment_succeeded"
	PaymentExceptionDuplicateSucceeded     = "duplicate_payment_succeeded"
	PaymentExceptionClosedOrderSucceeded   = "closed_order_payment_succeeded"
	PaymentExceptionUnderpaidSucceeded     = "underpaid_payment_succeeded"
	PaymentExceptionPayerIPMismatch        = "payer_ip_mismatch_payment_succeeded"
	PaymentExceptionRechargeFrozen         = "recharge_frozen_conflict"
	PaymentExceptionRechargeAmountMismatch = "recharge_amount_mismatch"
	PaymentExceptionRechargeDuplicate      = "recharge_duplicate_succeeded"
)

// 充值网关单号保留前缀；out_trade_no 必须带此前缀才进入充值实收分流。
const RechargeGatewayOrderPrefix = "RGP"

// 支付提供方常量
const (
	PaymentProviderOfficial  = "official"
	PaymentProviderEpay      = "epay"
	PaymentProviderEpusdt    = "epusdt"
	PaymentProviderBepusdt   = "bepusdt"
	PaymentProviderDujiaoPay = "dujiaopay"
	PaymentProviderOkpay     = "okpay"
	PaymentProviderTokenpay  = "tokenpay"
	PaymentProviderWallet    = "wallet"
)

// 支付渠道类型常量
const (
	PaymentChannelTypeWechat    = "wechat"
	PaymentChannelTypeWxpay     = "wxpay"
	PaymentChannelTypeAlipay    = "alipay"
	PaymentChannelTypePaypal    = "paypal"
	PaymentChannelTypeStripe    = "stripe"
	PaymentChannelTypeQqpay     = "qqpay"
	PaymentChannelTypeUsdt      = "usdt"
	PaymentChannelTypeUsdtTrc20 = "usdt-trc20"
	PaymentChannelTypeUsdcTrc20 = "usdc-trc20"
	PaymentChannelTypeTrx       = "trx"
	PaymentChannelTypeBalance   = "balance"
)

// 支付渠道付款角色常量
const (
	PaymentRoleGuest  = "guest"
	PaymentRoleMember = "member"
)

// 支付付款类型常量
const (
	PaymentTypeWallet = "wallet"
	PaymentTypeOrder  = "order"
)

// 支付交互方式常量
const (
	PaymentInteractionQR       = "qr"
	PaymentInteractionRedirect = "redirect"
	PaymentInteractionWAP      = "wap"
	PaymentInteractionPage     = "page"
	PaymentInteractionBalance  = "balance"
)

// BEpusdt 订单接口模式常量
const (
	PaymentBepusdtOrderModeTransaction = "transaction"
	PaymentBepusdtOrderModeCashier     = "cashier"
)

// Epusdt 订单接口模式常量
const (
	PaymentEpusdtOrderModeTransaction = "transaction"
	PaymentEpusdtOrderModeCashier     = "cashier"
)

// DujiaoPay 订单接口模式常量
const (
	PaymentDujiaoPayOrderModeTransaction = "transaction"
	PaymentDujiaoPayOrderModeCashier     = "cashier"
)

// 钱包交易类型常量
const (
	WalletTxnTypeRecharge    = "recharge"
	WalletTxnTypeOrderPay    = "order_pay"
	WalletTxnTypeOrderRefund = "order_refund"
	WalletTxnTypeAdminAdjust = "admin_adjust"
	WalletTxnTypeAdminRefund = "admin_refund"
	WalletTxnTypeGiftCard    = "gift_card_redeem"
	// WalletTxnTypeOrderUnderpaidCredit 记录"支付成功但金额不足以履约订单"时转入用户余额的款项。
	WalletTxnTypeOrderUnderpaidCredit = "order_underpaid_credit"
)

// 钱包交易方向常量
const (
	WalletTxnDirectionIn  = "in"
	WalletTxnDirectionOut = "out"
)

// 钱包充值状态常量
const (
	WalletRechargeStatusPending           = "pending"
	WalletRechargeStatusSuccess           = "success"
	WalletRechargeStatusFailed            = "failed"
	WalletRechargeStatusExpired           = "expired"
	WalletRechargeStatusPartiallyRefunded = "partially_refunded"
	WalletRechargeStatusRefunded          = "refunded"
)

// 推广返利状态常量
const (
	AffiliateProfileStatusActive   = "active"
	AffiliateProfileStatusDisabled = "disabled"
)

// 推广返利佣金状态常量
const (
	AffiliateCommissionStatusPendingConfirm = "pending_confirm"
	AffiliateCommissionStatusAvailable      = "available"
	AffiliateCommissionStatusRejected       = "rejected"
	AffiliateCommissionStatusWithdrawn      = "withdrawn"
)

// 推广返利佣金类型常量
const (
	AffiliateCommissionTypeOrder = "order"
)

// 推广返利提现状态常量
const (
	AffiliateWithdrawStatusPendingReview = "pending_review"
	AffiliateWithdrawStatusRejected      = "rejected"
	AffiliateWithdrawStatusPaid          = "paid"
)

// 推广返利提现审核动作常量
const (
	AffiliateWithdrawActionReject = "reject"
	AffiliateWithdrawActionPay    = "pay"
)

// 易支付回调常量
const (
	EpayTradeStatusSuccess = "TRADE_SUCCESS"
	EpayCallbackSuccess    = "success"
	EpayCallbackFail       = "fail"
	EpayPayTypeQRCode      = "qrcode"
)

// 支付宝回调常量
const (
	AlipayTradeStatusSuccess      = "TRADE_SUCCESS"
	AlipayTradeStatusFinished     = "TRADE_FINISHED"
	AlipayTradeStatusClosed       = "TRADE_CLOSED"
	AlipayTradeStatusWaitBuyerPay = "WAIT_BUYER_PAY"
	AlipayCallbackSuccess         = "success"
	AlipayCallbackFail            = "fail"
)

// BEpusdt 回调常量
const (
	BepusdtCallbackSuccess = "success"
	BepusdtCallbackFail    = "fail"
)

// epusdt（GMPay）回调常量
const (
	EpusdtCallbackSuccess = "ok"
	EpusdtCallbackFail    = "fail"
)

// OKPAY 回调常量
const (
	OkpayCallbackSuccess = `{"status":"success"}`
	OkpayCallbackFail    = `{"status":"fail"}`
)

// TokenPay 回调常量
const (
	TokenPayCallbackSuccess = "ok"
	TokenPayCallbackFail    = "fail"
)

// 文章类型常量
const (
	PostTypeBlog   = "blog"
	PostTypeNotice = "notice"
)

// 商品购买身份常量
const (
	ProductPurchaseGuest  = "guest"
	ProductPurchaseMember = "member"
)

// 商品库存状态常量
const (
	ProductStockStatusUnlimited  = "unlimited"
	ProductStockStatusInStock    = "in_stock"
	ProductStockStatusLowStock   = "low_stock"
	ProductStockStatusOutOfStock = "out_of_stock"
)

// 公开库存展示模式与档位常量
const (
	ProductStockDisplayExact  = "exact"
	ProductStockDisplayStatus = "status"
	ProductStockDisplayRange  = "range"
	ProductStockDisplayHidden = "hidden"

	ProductStockDisplayRange1To5    = "range_1_5"
	ProductStockDisplayRange6To20   = "range_6_20"
	ProductStockDisplayRange21To50  = "range_21_50"
	ProductStockDisplayRange51To100 = "range_51_100"
	ProductStockDisplayRange100Plus = "range_100_plus"
)

// 手动库存常量
const (
	ManualStockUnlimited = -1
)

// 优惠券类型常量
const (
	CouponTypeFixed   = "fixed"
	CouponTypePercent = "percent"
)

// 活动价类型常量
const (
	PromotionTypeFixed        = "fixed"
	PromotionTypePercent      = "percent"
	PromotionTypeSpecialPrice = "special_price"
)

// 适用范围常量
const (
	ScopeTypeProduct = "product"
)

// 用户状态常量
const (
	UserStatusActive   = "active"
	UserStatusDisabled = "disabled"
)

// 第三方登录提供方常量
const (
	UserOAuthProviderTelegram = "telegram"
	UserOAuthProviderGoogle   = "google"
)

// 登录日志状态常量
const (
	LoginLogStatusSuccess = "success"
	LoginLogStatusFailed  = "failed"
)

// 登录日志失败原因常量
const (
	LoginLogFailReasonBadRequest           = "bad_request"
	LoginLogFailReasonCaptchaRequired      = "captcha_required"
	LoginLogFailReasonCaptchaInvalid       = "captcha_invalid"
	LoginLogFailReasonCaptchaConfigInvalid = "captcha_config_invalid"
	LoginLogFailReasonCaptchaVerifyFailed  = "captcha_verify_failed"
	LoginLogFailReasonInvalidEmail         = "invalid_email"
	LoginLogFailReasonInvalidCredentials   = "invalid_credentials"
	LoginLogFailReasonEmailNotVerified     = "email_not_verified"
	LoginLogFailReasonUserDisabled         = "user_disabled"
	LoginLogFailReasonTelegramInvalid      = "telegram_invalid"
	LoginLogFailReasonTelegramExpired      = "telegram_expired"
	LoginLogFailReasonTelegramReplayed     = "telegram_replayed"
	LoginLogFailReasonTelegramConfig       = "telegram_config_invalid"
	LoginLogFailReasonGoogleInvalid        = "google_invalid"
	LoginLogFailReasonGoogleConfig         = "google_config_invalid"
	LoginLogFailReasonInternalError        = "internal_error"
	LoginLogFailReasonInvalidTOTPCode      = "invalid_totp_code"
	LoginLogFailReasonInvalidRecoveryCode  = "invalid_recovery_code"
	LoginLogFailReasonChallengeInvalid     = "challenge_invalid"
	LoginLogFailReasonTooManyAttempts      = "too_many_attempts"
	// LoginLogPasswordOK2FAPending 第一步密码通过，等待 TOTP 验证
	LoginLogPasswordOK2FAPending = "password_ok_2fa_pending"
)

// 登录日志来源常量
const (
	LoginLogSourceWeb      = "web"
	LoginLogSourceTelegram = "telegram"
	LoginLogSourceGoogle   = "google"
)

// 验证码用途常量
const (
	VerifyPurposeRegister       = "register"
	VerifyPurposeReset          = "reset"
	VerifyPurposeTelegramBind   = "telegram_bind"
	VerifyPurposeChangeEmailOld = "change_email_old"
	VerifyPurposeChangeEmailNew = "change_email_new"
)

// 验证码提供方常量
const (
	CaptchaProviderNone      = "none"
	CaptchaProviderImage     = "image"
	CaptchaProviderTurnstile = "turnstile"
)

// 验证码校验场景常量
const (
	CaptchaSceneLogin            = "login"
	CaptchaSceneRegisterSendCode = "register_send_code"
	CaptchaSceneResetSendCode    = "reset_send_code"
	CaptchaSceneGuestCreateOrder = "guest_create_order"
	CaptchaSceneGiftCardRedeem   = "gift_card_redeem"
)

// 通知中心事件常量
const (
	NotificationEventWalletRechargeSuccess    = "wallet_recharge_success"
	NotificationEventOrderPaidSuccess         = "order_paid_success"
	NotificationEventManualFulfillmentPending = "manual_fulfillment_pending"
	NotificationEventExceptionAlert           = "exception_alert"
	NotificationEventExceptionAlertCheck      = "exception_alert_check"
)

// 通知中心渠道常量
const (
	NotificationChannelEmail    = "email"
	NotificationChannelTelegram = "telegram"
	NotificationChannelFeishu   = "feishu"
)

// 通知中心异常阈值类型常量
const (
	NotificationAlertTypeOutOfStockProducts = "out_of_stock_products"
	NotificationAlertTypeLowStockProducts   = "low_stock_products"
	NotificationAlertTypePendingOrders      = "pending_payment_orders"
	NotificationAlertTypePaymentsFailed     = "payments_failed"
)

// 队列常量
const (
	QueueDefault                    = "default"
	TaskOrderStatusEmail            = "order:status_email"
	TaskWalletRechargeRefundEmail   = "wallet:recharge_refund_email"
	TaskOrderAutoFulfill            = "order:auto_fulfill"
	TaskOrderTimeoutCancel          = "order:timeout_cancel"
	TaskOrderExpireSweep            = "order:expire_sweep"
	TaskWalletRechargeExpire        = "wallet_recharge:timeout_expire"
	TaskNotificationDispatch        = "notification:dispatch"
	TaskAffiliateConfirmCommissions = "affiliate:confirm_commissions"
	TaskAffiliateOrderPaid          = "affiliate:order_paid"
	TaskResellerConfirmLedger       = "reseller:confirm_ledger"
	TaskProcurementSubmit           = "procurement:submit"
	TaskProcurementPollStatus       = "procurement:poll_status"
	TaskProcurementSyncAccepted     = "procurement:sync_accepted"
	TaskUpstreamSyncProducts        = "upstream:sync_products"
	TaskUpstreamSyncStock           = "upstream:sync_stock"
	TaskReconciliationRun           = "reconciliation:run"
	TaskDownstreamCallback          = "downstream:callback"
	TaskBotNotify                   = "bot:notify"
	TaskTelegramBroadcast           = "telegram:broadcast"
	TaskGptRechargeSubmit           = "gpt:submit"
	TaskGptRechargeQuery            = "gpt:query"
	TaskGptRechargeReconcile        = "gpt:reconcile"
)

// Telegram Bot 群发常量
const (
	TelegramBroadcastRecipientTypeAll      = "all"
	TelegramBroadcastRecipientTypeSpecific = "specific"
	TelegramBroadcastStatusPending         = "pending"
	TelegramBroadcastStatusRunning         = "running"
	TelegramBroadcastStatusCompleted       = "completed"
	TelegramBroadcastStatusFailed          = "failed"
)

// 采购单状态常量
const (
	ProcurementStatusPending           = "pending"
	ProcurementStatusSubmitted         = "submitted"
	ProcurementStatusAccepted          = "accepted"
	ProcurementStatusRejected          = "rejected"
	ProcurementStatusFailed            = "failed"
	ProcurementStatusPartiallyRefunded = "partially_refunded"
	ProcurementStatusFulfilled         = "fulfilled"
	ProcurementStatusCompleted         = "completed"
	ProcurementStatusRefunded          = "refunded"
	ProcurementStatusCanceled          = "canceled"
)

// 对接连接状态常量
const (
	ConnectionStatusPending  = "pending"
	ConnectionStatusActive   = "active"
	ConnectionStatusDisabled = "disabled"
)

// 对接协议类型常量
const (
	ConnectionProtocolDujiaoNext = "dujiao-next"
)

// API 凭证状态常量
const (
	ApiCredentialStatusPendingReview = "pending_review"
	ApiCredentialStatusApproved      = "approved"
	ApiCredentialStatusRejected      = "rejected"
	ApiCredentialStatusDisabled      = "disabled"
)

// 对账类型常量
const (
	ReconciliationTypeStatus = "status"
	ReconciliationTypeAmount = "amount"
	ReconciliationTypeFull   = "full"
)

// 对账任务状态常量
const (
	ReconciliationJobStatusPending   = "pending"
	ReconciliationJobStatusRunning   = "running"
	ReconciliationJobStatusCompleted = "completed"
	ReconciliationJobStatusFailed    = "failed"
)

// 缓存默认配置常量
const (
	RedisPrefixDefault = "dj"
)

// 设置键常量
const (
	SettingKeySiteConfig               = "site_config"
	SettingKeyOrderConfig              = "order_config"
	SettingKeySMTPConfig               = "smtp_config"
	SettingKeyCaptchaConfig            = "captcha_config"
	SettingKeyTelegramAuthConfig       = "telegram_auth_config"
	SettingKeyGoogleAuthConfig         = "google_auth_config"
	SettingKeyDashboardConfig          = "dashboard_config"
	SettingKeyNotificationCenterConfig = "notification_center_config"
	SettingKeyAffiliateConfig          = "affiliate_config"
	SettingKeyTelegramBotConfig        = "telegram_bot_config"
	SettingKeyTelegramBotRuntimeStatus = "telegram_bot_runtime_status"
	SettingKeyOrderEmailTemplateConfig = "order_email_template_config"
	// SettingKeyGptRechargeSubmitBreaker 熔断状态键：只能经受权恢复端点写入，
	// 通用设置接口不得直写。
	SettingKeyGptRechargeSubmitBreaker = "gpt_recharge_submit_breaker"
	// SettingKeyGptRechargeSubmitBreakerMock 内部测试通道（MOCK001）独立熔断行：
	// 与真实键物理隔离，Mock 连续失败只写本行，成功也只清本行计数；真实开售闸门
	// （Open/Status/Recover）只读真实键。该行仅由 gptrecharge 熔断按通道写入，
	// 不提供独立人工恢复端点（人工恢复仍只作用真实熔断）。
	SettingKeyGptRechargeSubmitBreakerMock = "gpt_recharge_submit_breaker_mock"
	// SettingKeyGptRechargeSaleSwitch 显式开售开关键：默认关闭，只能经受权开售端点
	// 写入（带操作者 / 原因 / 时间留痕），通用设置接口不得直写。
	SettingKeyGptRechargeSaleSwitch  = "gpt_recharge_sale_switch"
	SettingFieldSiteCurrency         = "currency"
	SettingFieldStorefrontTemplate   = "storefront_template"
	SettingFieldPaymentExpireMinutes = "payment_expire_minutes"
	SettingFieldSiteDefaultTheme     = "default_theme"

	SettingKeyNavConfig = "nav_config"

	SettingKeyWalletConfig        = "wallet_config"
	SettingFieldWalletOnlyPayment = "wallet_only_payment"

	SettingKeyCheckoutConfig               = "checkout_config"
	SettingFieldDefaultPaymentChannelID    = "default_payment_channel_id"
	SettingKeyPaymentConfig                = "payment_config"
	SettingFieldCustomerFeeEnabled         = "customer_fee_enabled"
	SettingFieldReuseLegacyOrderFeePayment = "reuse_legacy_order_fee_payment"
	SettingKeyPaymentRecoveryConfig        = "payment_recovery_config"
	SettingFieldLatePaymentAutoRecover     = "late_payment_auto_recover"

	SettingKeyRegistrationConfig            = "registration_config"
	SettingFieldRegistrationEnabled         = "registration_enabled"
	SettingFieldEmailVerificationEnabled    = "email_verification_enabled"
	SettingFieldEmailDomainAllowlistEnabled = "email_domain_allowlist_enabled"
	SettingFieldAllowedEmailDomains         = "allowed_email_domains"
	SettingFieldRegistrationInviteOnly      = "invite_only_enabled"

	SettingKeyOrderRiskControlConfig = "order_risk_control_config"

	SettingKeyUpstreamSyncConfig        = "upstream_sync_config"
	SettingFieldUpstreamSyncIntervalMin = "interval_minutes"
	SettingFieldUpstreamPreOrderCheck   = "pre_order_stock_check_enabled"
	SettingFieldUpstreamSyncPageSize    = "sync_page_size"
	SettingFieldUpstreamSyncMaxPages    = "sync_max_pages"
	SettingFieldUpstreamSyncConcurrency = "sync_conn_concurrency"

	SettingKeyCallbackRoutesConfig = "callback_routes_config"

	SettingKeyHomeAnnouncement   = "home_announcement"
	SettingFieldPaymentCallback  = "payment_callback"
	SettingFieldDujiaoPayWebhook = "dujiaopay_webhook"
	SettingFieldPaypalWebhook    = "paypal_webhook"
	SettingFieldStripeWebhook    = "stripe_webhook"
	SettingFieldUpstreamCallback = "upstream_callback"

	// 默认回调路由路径
	DefaultPaymentCallbackPath  = "/api/v1/payments/callback"
	DefaultDujiaoPayWebhookPath = "/api/v1/payments/webhook/dujiaopay"
	DefaultPaypalWebhookPath    = "/api/v1/payments/webhook/paypal"
	DefaultStripeWebhookPath    = "/api/v1/payments/webhook/stripe"
	DefaultUpstreamCallbackPath = "/api/v1/upstream/callback"
)

// 币种常量
const (
	SiteCurrencyDefault = "CNY"
)

// 店面模板常量（站长全局选择的用户前台模板）
const (
	StorefrontTemplateClassic = "classic"
	StorefrontTemplateVault   = "vault"
	StorefrontTemplateAtelier = "atelier"
	StorefrontTemplateDefault = StorefrontTemplateClassic
)

// 站点默认主题常量（仅在用户未手动切换过主题时生效）
const (
	SiteThemeSystem  = "system"
	SiteThemeLight   = "light"
	SiteThemeDark    = "dark"
	SiteThemeDefault = SiteThemeLight
)

// 站点语言常量
const (
	LocaleZhCN = "zh-CN"
	LocaleZhTW = "zh-TW"
	LocaleEnUS = "en-US"
)

// 支持的站点语言顺序（含回退顺序）
var SupportedLocales = []string{LocaleZhCN, LocaleZhTW, LocaleEnUS}

// 通知业务类型常量
const (
	NotificationBizTypeOrder           = "order"
	NotificationBizTypeWalletRecharge  = "wallet_recharge"
	NotificationBizTypeDashboardAlert  = "dashboard_alert"
	NotificationBizTypePaymentCallback = "payment_callback"
	NotificationBizTypeProcurement     = "procurement"
	NotificationBizTypeReconciliation  = "reconciliation"
)

// 对账差异类型常量
const (
	MismatchTypeStatus = "status"
	MismatchTypeAmount = "amount"
	MismatchTypeBoth   = "both"
)

// 卡密批次来源常量
const (
	CardSecretSourceManual = "manual"
	CardSecretSourceCSV    = "csv"
)

// 导出格式常量
const (
	ExportFormatCSV = "csv"
	ExportFormatTXT = "txt"
)

// Banner 位置常量
const (
	BannerPositionHomeHero = "home_hero"
)

// Banner 跳转类型常量
const (
	BannerLinkTypeNone     = "none"
	BannerLinkTypeInternal = "internal"
	BannerLinkTypeExternal = "external"
)
