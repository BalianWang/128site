// Package routingmerchant 按卡前缀与保留 UUID 前缀把创建/查询分流到真实商户
// 或内部模拟商户。它是纯包装层：不写日志、不解析上游自由文本、不做重试或回落，
// 所有敏感字段（卡密、邮箱、账号凭据、API Key）只在入参结构内原样下传。
//
// 真实四档（PLUS/PRO5/PRO20/PRO50）与 Mock001 的价格、库存、回调、履约语义均由
// 各自的商户实现与应用层负责；本包只保证通道不串用、批量不超限、结果不丢序。
package routingmerchant

import (
	"context"
	"fmt"
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// queryBatchLimit 是单次 Query 允许的最大 UUID 数；与商户契约的批量上限一致，
// 超过时由 Router 自动分块，避免把超限请求发到上游。
const queryBatchLimit = 100

// realPlanCodes 是真实商户受理的四个套餐归属码。PlanCodeFromCardKey 只会返回
// 这四个、mock001 或空串；显式白名单让未来新增套餐在未接线时保持拒绝（fail-closed），
// 而不是被默认当成真实单发出。
var realPlanCodes = map[string]struct{}{
	"plus":  {},
	"pro5":  {},
	"pro20": {},
	"pro50": {},
}

// Router 实现 contract.Merchant 与 contract.AuthCapability，把调用按通道转发。
// channel 为 nil 表示测试通道被禁用：即使传入了 mock 客户端，Mock 路径也不可用
// （创建在授权处拒绝，查询在调用真实上游前整体报未配置）。
type Router struct {
	real    gptcontract.Merchant
	mock    gptcontract.Merchant
	channel gptcontract.RechargeTestChannel
}

// New 构造分流 Router。real/mock 均可为 nil（对应通道未装配）；channel 为 nil 时
// 测试通道视为禁用。
func New(real, mock gptcontract.Merchant, channel gptcontract.RechargeTestChannel) *Router {
	return &Router{real: real, mock: mock, channel: channel}
}

// 编译期断言：Router 同时满足商户端口与授权能力端口。
var (
	_ gptcontract.Merchant       = (*Router)(nil)
	_ gptcontract.AuthCapability = (*Router)(nil)
)

// Create 按卡密前缀分流：
//   - mock001：先做账号级授权（白名单/就绪），授权失败映射为 ErrMerchantRejected，
//     不产生任何 HTTP 调用；通过后才调用 mock 商户；
//   - 真实四档：调用 real 商户；real 未配置时返回 ErrMerchantNotConfigured；
//   - 未知/空卡前缀：ErrMerchantRejected，绝不猜测通道。
//
// mock 客户端缺失时，即使账号已授权也返回 ErrMerchantNotConfigured（不回落真实）。
func (r *Router) Create(ctx context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	planCode := gptcontract.PlanCodeFromCardKey(input.CardKey)

	if planCode == gptcontract.TestPlanCode {
		if r.channel == nil {
			// 禁用通道没有授权语义：按拒绝处理，并保留固定的“测试通道不可用”哨兵。
			return gptcontract.Accepted{}, fmt.Errorf("%w: %w",
				gptcontract.ErrMerchantRejected, gptcontract.ErrTestChannelUnavailable)
		}
		// 授权在任何外呼之前；channel 实现只返回固定哨兵与受控 reason，
		// 不携带卡密/邮箱/凭据，因此错误链可安全向上传递。
		if err := r.channel.AuthorizeMockCreate(input.AccountID); err != nil {
			return gptcontract.Accepted{}, fmt.Errorf("%w: %w",
				gptcontract.ErrMerchantRejected, err)
		}
		if r.mock == nil {
			return gptcontract.Accepted{}, gptcontract.ErrMerchantNotConfigured
		}
		return r.mock.Create(ctx, input)
	}

	if _, ok := realPlanCodes[planCode]; ok {
		if r.real == nil {
			return gptcontract.Accepted{}, gptcontract.ErrMerchantNotConfigured
		}
		return r.real.Create(ctx, input)
	}

	// 空卡、未知前缀以及未来未接线的新套餐一律拒绝，不发 HTTP。
	return gptcontract.Accepted{}, gptcontract.ErrMerchantRejected
}

// Query 按保留 Mock UUID 前缀把请求分区，每通道按 100 条分块调用，再按输入 UUID
// 队列顺序合并：
//   - 同一请求 UUID 重复出现时，每次都回填该 UUID 的结果组（保留重复请求证据）；
//   - 同一 UUID 的多条上游结果（含互相冲突的状态）全部保留，由应用层判定转人工；
//   - 上游未返回的 UUID（未知/漏项）不产生输出；
//   - mock 通道不可用且批次含 Mock UUID 时，在调用 real 之前整体返回
//     ErrMerchantNotConfigured，不允许部分成功，也绝不把 Mock ID 发给真实上游；
//   - 任一分块调用失败，整批返回错误，不重试、不回落另一通道。
func (r *Router) Query(ctx context.Context, ids []string) ([]gptcontract.Result, error) {
	// 先归一化并保留原始请求队列；空白 ID 与真实客户端的裁剪口径一致地跳过。
	queue := make([]string, 0, len(ids))
	mockIDs := make([]string, 0)
	realIDs := make([]string, 0)
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		queue = append(queue, id)
		if gptcontract.IsMockOrderUUID(id) {
			mockIDs = append(mockIDs, id)
		} else {
			realIDs = append(realIDs, id)
		}
	}
	if len(queue) == 0 {
		return nil, nil
	}

	// Mock 不可用的前置检查必须先于任何真实调用：含 Mock ID 时不允许把混合批
	// 部分发往真实通道（设计 §4.4：测试 ID 在 mock 未配置时直接报错）。
	if len(mockIDs) > 0 && (r.mock == nil || r.channel == nil) {
		return nil, gptcontract.ErrMerchantNotConfigured
	}
	if len(realIDs) > 0 && r.real == nil {
		return nil, gptcontract.ErrMerchantNotConfigured
	}

	// 按 UUID 保留上游返回顺序的全部结果行；重复/冲突行以切片累积，不做去重或择一。
	index := make(map[string][]gptcontract.Result, len(queue))

	// 先真实后 Mock：任一通道分块失败即整体返回，不重试、不把失败批次换道重发。
	if err := r.queryChunks(ctx, r.real, realIDs, index); err != nil {
		return nil, err
	}
	if err := r.queryChunks(ctx, r.mock, mockIDs, index); err != nil {
		return nil, err
	}

	// 严格按输入队列回填：重复请求位置会再次追加同一结果组，保持队列语义。
	out := make([]gptcontract.Result, 0, len(queue))
	for _, id := range queue {
		out = append(out, index[id]...)
	}
	return out, nil
}

// queryChunks 按 queryBatchLimit 分块调用单个商户，并把结果按去空白后的 UUID
// 累积进 index。空 UUID 的结果行无法归属任何请求，直接忽略。
func (r *Router) queryChunks(
	ctx context.Context,
	merchant gptcontract.Merchant,
	ids []string,
	index map[string][]gptcontract.Result,
) error {
	for start := 0; start < len(ids); start += queryBatchLimit {
		end := start + queryBatchLimit
		if end > len(ids) {
			end = len(ids)
		}
		results, err := merchant.Query(ctx, ids[start:end])
		if err != nil {
			// 不包装上游错误：ErrMerchantProtocol/Rejected 等哨兵与受控字段保持原样，
			// 路由层不新增任何可能携带敏感信息的文本。
			return err
		}
		for i := range results {
			uuid := strings.TrimSpace(results[i].UpstreamUUID)
			if uuid == "" {
				continue
			}
			index[uuid] = append(index[uuid], results[i])
		}
	}
	return nil
}

// AuthorizationContractReady 只委托真实商户的授权契约能力。
// Mock 客户端或测试通道是否就绪都不能放行真实销售闸门（设计 §4.4）；
// 真实客户端未实现 AuthCapability（或为 nil）时按未就绪处理。
func (r *Router) AuthorizationContractReady() bool {
	if r == nil || r.real == nil {
		return false
	}
	capability, ok := r.real.(gptcontract.AuthCapability)
	return ok && capability.AuthorizationContractReady()
}
