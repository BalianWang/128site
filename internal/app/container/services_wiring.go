package container

// wireServiceDependencies 收口构造后才能建立的双向或延迟依赖。
func (c *Container) wireServiceDependencies() {
	c.UserAuthService.SetMemberLevelService(c.MemberLevelService)
	c.OrderRefundService.SetResellerAccounting(c.ResellerAccountingLedger)
	c.PaymentService.SetMemberLevelService(c.MemberLevelService)
	c.PaymentService.SetProcurementService(c.ProcurementOrderService)
	c.PaymentService.SetDownstreamCallbackService(c.DownstreamCallbackService)
	c.PaymentService.SetRechargeReceiptApplier(c.GptRechargeService)
	c.OrderService.SetRechargeExpiryChecker(c.PaymentService)
	// 关单前查证失败留痕 / 人工复核标记端口：复用既有充值任务审计事件与冻结入口。
	c.OrderService.SetRecheckAuditor(c.GptRechargeStore)
	// 目录 / 下单 / 发起支付共用同一收款资格判定（缺陷 N20）：下单侧直接复用
	// 支付服务的实现，币种由订单服务按当前站点设置自行比较。
	c.OrderService.SetRechargeCollectability(c.GptRechargeService)
	c.FulfillmentService.SetDownstreamCallbackService(c.DownstreamCallbackService)
}
