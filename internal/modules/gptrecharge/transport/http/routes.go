package gpthttp

import (
	"github.com/gin-gonic/gin"
)

// RegisterStorefrontRoutes 注册订阅充值前台路由；匿名访问，浏览器写入口挂 CSRF 令牌校验。
// 回调路径为 GET、无 Cookie 语义，不在本组中间件作用域内。readLimiter 只读目录限流，
// writeLimiter 写接口限流，均按 IP 分桶。
func RegisterStorefrontRoutes(
	group *gin.RouterGroup,
	storefront *StorefrontHandler,
	access *Handler,
	sessions *SessionHandler,
	csrf gin.HandlerFunc,
	readLimiter gin.HandlerFunc,
	writeLimiter gin.HandlerFunc,
) {
	recharge := group.Group("/gpt-recharge")

	// 目录是匿名只读拉取：挂只读限流，避免页面反复刷新 / 爬虫把库存计数打到后端。
	readGroup := recharge.Group("")
	if readLimiter != nil {
		readGroup.Use(readLimiter)
	}
	readGroup.GET("/plans", storefront.Plans)
	recharge.POST("/browser", storefront.Browser)

	protected := recharge.Group("", csrf)
	if writeLimiter != nil {
		protected.Use(writeLimiter)
	}
	protected.POST("/orders", storefront.CreateOrder)
	protected.GET("/orders/:order_id", func(c *gin.Context) { access.GetRechargeOrder(c, defaultSiteID) })
	protected.POST("/orders/:order_id/pay", storefront.Pay)
	protected.POST("/orders/:order_id/recheck", storefront.Recheck)
	protected.POST("/orders/:order_id/recovery-code", func(c *gin.Context) { access.IssueRecovery(c, defaultSiteID) })
	protected.POST("/recover", func(c *gin.Context) { access.Recover(c, defaultSiteID) })
	if sessions != nil {
		protected.POST("/sessions", sessions.Submit)
		protected.DELETE("/sessions/:session_ref", sessions.Destroy)
		protected.POST("/orders/:order_id/session", sessions.Attach)
	}
}

// RegisterAdminRoutes 注册订阅充值后台只读路由；鉴权与 RBAC 由上层中间件保证。
func RegisterAdminRoutes(admin gin.IRoutes, handler *AdminHandler) {
	admin.GET("/gpt-recharge/orders", handler.ListTasks)
	admin.GET("/gpt-recharge/orders/:id", handler.GetTask)
	admin.POST("/gpt-recharge/orders/:id/contact", handler.RevealContact)
	admin.POST("/gpt-recharge/orders/:id/reveal-session", handler.RevealSession)
	admin.POST("/gpt-recharge/orders/:id/query", handler.Query)
	admin.POST("/gpt-recharge/orders/:id/review", handler.Review)
	admin.GET("/gpt-recharge/receipts", handler.ListReceipts)
}

// RegisterAdminFinanceWriteRoutes 注册充值后台财务写路由（认领退款 / 到账落账 /
// 冲正登记 / 未决解冻），与既有财务写操作同挂支付合规声明闸。
func RegisterAdminFinanceWriteRoutes(admin gin.IRoutes, handler *AdminHandler) {
	admin.POST("/gpt-recharge/receipts/:id/begin-refund", handler.BeginRefund)
	admin.POST("/gpt-recharge/orders/:id/refund-decision", handler.RefundDecision)
	admin.POST("/gpt-recharge/receipts/:id/confirm-refund", handler.ConfirmRefund)
	admin.POST("/gpt-recharge/receipts/:id/reversal", handler.RecordReversal)
	admin.POST("/gpt-recharge/receipts/:id/resolve-unpaid-refund", handler.ResolveUnpaidRefund)
}

// RegisterAdminInventoryRoutes 注册内部卡库存只读汇总路由（缺陷 29）：只有 SKU
// 与各状态计数，没有码体与导出入口，普通卡一律不计入。
func RegisterAdminInventoryRoutes(admin gin.IRoutes, handler *InventoryHandler) {
	admin.GET("/gpt-recharge/inventory", handler.RechargeInventory)
}

// RegisterAdminSaleSwitchRoutes 注册开售开关后台路由：GET 只读状态（support /
// integration / finance），POST 受权变更（仅 integration）。开关默认关闭；
// 关闭在下一次开售判定立即生效。
func RegisterAdminSaleSwitchRoutes(admin gin.IRoutes, handler *AdminHandler) {
	admin.GET("/gpt-recharge/sale-switch", handler.GetSaleSwitch)
	admin.POST("/gpt-recharge/sale-switch", handler.SetSaleSwitch)
}

// RegisterAdminBreakerRoutes 注册熔断后台路由：GET 只读状态，POST 受权人工恢复。
// RBAC 由策略集区分：GET 为 support/integration/finance，POST recover 仅 integration。
func RegisterAdminBreakerRoutes(admin gin.IRoutes, handler *AdminHandler) {
	admin.GET("/gpt-recharge/breaker", handler.GetBreaker)
	admin.POST("/gpt-recharge/breaker/recover", handler.RecoverBreaker)
}
