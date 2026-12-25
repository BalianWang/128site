package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

var (
	// ErrPollNotReady 任务不存在、已终态、已冻结或未绑定上游 UUID，不参与本轮查询。
	ErrPollNotReady = errors.New("recharge poll not ready")
	// ErrSettleConflict 落账 CAS 未命中：并发竞争、旧代次或状态已被推进。
	ErrSettleConflict = errors.New("recharge settle conflict")
	// ErrSettleNoCard 本单没有预留内部卡，不能落账。
	ErrSettleNoCard = errors.New("recharge settle reserved card missing")
	// ErrSettleEvidenceMismatch 上游回包与本地受理事实（UUID / 卡密钥）不符。
	ErrSettleEvidenceMismatch = errors.New("recharge settle evidence mismatch")
)

// 订阅核验子状态（merchant-api.md subscription_verification_state）。
const (
	verificationStateNeedsAttention = "needs_attention"
	verificationStateFailed         = "failed"
)

// ErrReviewInvalid 复用合同层复核拒绝哨兵，传输层按 400 映射。
var ErrReviewInvalid = gptcontract.ErrReviewInvalid

// RechargeSlotGate 外呼额度窄端口；实现为共享协调器。
type RechargeSlotGate interface {
	TakeMerchantSlot(ctx context.Context, egress string) (bool, error)
}

// PollOptions 查询 / 落账编排服务的构造参数。
type PollOptions struct {
	Store    gptcontract.Store
	Merchant gptcontract.Merchant
	Cards    gptcontract.RechargeCardSource
	Gate     RechargeSlotGate
	Alerts   gptcontract.AlertSink
	Now      func() time.Time
}

// PollService 按任务查询上游商户结果，并把可交付结果原子落账；不确定结果转人工复核。
type PollService struct {
	store    gptcontract.Store
	merchant gptcontract.Merchant
	cards    gptcontract.RechargeCardSource
	gate     RechargeSlotGate
	alerts   gptcontract.AlertSink
	now      func() time.Time
}

// NewPollService 构造查询 / 落账编排服务；缺省时钟取本地当前时间。
func NewPollService(opts PollOptions) *PollService {
	requireNonNil(opts.Store, "store")
	requireNonNil(opts.Merchant, "merchant")
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	return &PollService{
		store:    opts.Store,
		merchant: opts.Merchant,
		cards:    opts.Cards,
		gate:     opts.Gate,
		alerts:   opts.Alerts,
		now:      now,
	}
}

// Poll 按任务查询上游结果。只查询已绑定 UUID 的在途任务；缺项 / 重复 / 未知项
// 独立处理，不串单。查询失败返回错误由调用方按重试策略处理，任务事实不被改写。
func (s *PollService) Poll(ctx context.Context, taskID uint, attempt uint64) error {
	now := s.now().UTC()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return ErrPollNotReady
	}
	if uint64(task.AttemptNo) != attempt {
		return ErrStaleAttempt
	}
	if task.FrozenReason != "" {
		return ErrPollNotReady
	}
	if task.Status != gptdomain.StatusProcessing && task.Status != gptdomain.StatusVerification {
		return ErrPollNotReady
	}
	if task.UpstreamUUID == nil || strings.TrimSpace(*task.UpstreamUUID) == "" {
		return ErrPollNotReady
	}

	// 后台单笔查询同样消耗共享外呼额度；闸门缺失按 fail-closed 拒绝外呼，
	// 与 Submit 口径一致。额度不足 / 限流不可用时保持在途，不对外呼。
	if s.gate == nil {
		return ErrPollNotReady
	}
	slot, err := s.gate.TakeMerchantSlot(ctx, pollEgress(task))
	if err != nil || !slot {
		_, _ = s.store.ScheduleNextAction(task.ID, task.Version, now.Add(queryInitialDelay), now)
		return nil
	}

	results, err := s.merchant.Query(ctx, []string{strings.TrimSpace(*task.UpstreamUUID)})
	if err != nil {
		s.alert("query_failed", task, err.Error())
		return err
	}

	result := matchResultByUUID(results, strings.TrimSpace(*task.UpstreamUUID))
	if result == nil {
		// 漏项：上游未回该单，保持在途，等待下一轮查询。
		return nil
	}
	return s.dispatch(task, *result, now)
}

// ApplyResults 批量查询结果逐 UUID 匹配分流；缺项保持在途，重复项只取首条，不串单。
// 供周期补偿合并查询后复用 T10 分流 / 落账逻辑；结果未覆盖的任务不被改写。
func (s *PollService) ApplyResults(_ context.Context, results []gptcontract.Result) error {
	now := s.now().UTC()
	seen := make(map[string]struct{})
	for i := range results {
		result := results[i]
		uuid := strings.TrimSpace(result.UpstreamUUID)
		if uuid == "" {
			continue
		}
		if _, dup := seen[uuid]; dup {
			continue
		}
		seen[uuid] = struct{}{}

		task, err := s.store.GetTaskByUpstreamUUID(uuid)
		if err != nil {
			s.alert("apply_lookup_failed", nil, err.Error())
			continue
		}
		if task == nil || task.FrozenReason != "" {
			continue
		}
		if task.Status != gptdomain.StatusProcessing && task.Status != gptdomain.StatusVerification {
			continue
		}
		if err := s.dispatch(task, result, now); err != nil {
			s.alert("apply_dispatch_failed", task, err.Error())
		}
	}
	return nil
}

// Settle 复核本地受理事实后把上游成功结果原子落账；重复回包幂等，不二次核销 / 交付。
func (s *PollService) Settle(taskID uint, attempt uint64, result gptcontract.Result) error {
	now := s.now().UTC()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return ErrPollNotReady
	}
	if uint64(task.AttemptNo) != attempt {
		return ErrStaleAttempt
	}
	if task.Status != gptdomain.StatusProcessing && task.Status != gptdomain.StatusVerification {
		return ErrPollNotReady
	}
	if task.FrozenReason != "" {
		return ErrPollNotReady
	}
	if task.UpstreamUUID == nil ||
		strings.TrimSpace(*task.UpstreamUUID) != strings.TrimSpace(result.UpstreamUUID) {
		return ErrSettleEvidenceMismatch
	}

	// 持卡事实复核：预留卡与受理快照卡密钥必须一致；证据不足 / 不符转人工，不放卡。
	card, err := s.cards.ReservedRechargeCard(task.ChildOrderID)
	if err != nil {
		s.alert("card_lookup_failed", task, err.Error())
		return err
	}
	if card.CardID == 0 {
		// 无预留卡：登记人工复核原因，避免无意义重复轮询。
		s.alert("settle_no_card", task, "reserved card missing")
		_, _ = s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
			"reserved_card_missing", gptcontract.EvidenceMerchantQuery, now)
		return ErrSettleNoCard
	}
	switch strings.TrimSpace(result.CardKey) {
	case "":
		// 回包缺卡密钥：证据不足，转人工核对，不按成功落账。
		s.alert("card_key_missing", task, "result card key empty")
		_, _ = s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
			"card_key_missing", gptcontract.EvidenceMerchantQuery, now)
		return ErrSettleEvidenceMismatch
	case card.CardKey:
	default:
		s.alert("card_key_mismatch", task, "result card key does not match reserved card")
		_, _ = s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
			"card_key_mismatch", gptcontract.EvidenceMerchantQuery, now)
		return ErrSettleEvidenceMismatch
	}

	// 归属复核：受理快照必须能证明"这次核销的卡、目标、套餐、代次"与受理事实一致。
	// 任一不符 / 缺失即视为不可证明归属，冻结待核，不换卡、不自动重发（缺陷 15）。
	if reason := settleAttributionGap(task, card, result); reason != "" {
		s.alert("settle_attribution_mismatch", task, reason)
		_, _ = s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
			reason, gptcontract.EvidenceMerchantQuery, now)
		return ErrSettleEvidenceMismatch
	}

	ok, err := s.store.Settle(task.ID, task.Version, task.AttemptNo, result, now)
	if err != nil {
		if errors.Is(err, gptcontract.ErrSettleConflict) {
			// 事务已整体回滚（卡未核销、无交付、父子单未推进）：按可重查的冲突上报。
			s.alert("settle_conflict", task, err.Error())
			return ErrSettleConflict
		}
		s.alert("settle_failed", task, err.Error())
		return err
	}
	if !ok {
		return ErrSettleConflict
	}
	return nil
}

// settleAttributionGap 复核上游成功结果与受理归属快照是否同源；返回空串表示可核销。
// 快照缺失（历史任务 / 受理时未落证据）同样视为不可证明，转人工核对。
func settleAttributionGap(task *gptdomain.Task, card gptcontract.ReservedCard, result gptcontract.Result) string {
	switch {
	case task.AttributedOrderType == "":
		return "attribution_order_type_missing"
	case task.AttributedPlanType == "":
		return "attribution_plan_type_missing"
	case task.AttributedCardDigest == "":
		return "attribution_card_missing"
	case task.AttributedEmailDigest == "":
		return "attribution_email_missing"
	case task.AttributedAttemptNo != task.AttemptNo:
		return "attribution_stale_attempt"
	}
	if strings.ToLower(strings.TrimSpace(result.OrderType)) != task.AttributedOrderType {
		return "result_order_type_mismatch"
	}
	if strings.ToLower(strings.TrimSpace(result.PlanType)) != task.AttributedPlanType {
		return "result_plan_type_mismatch"
	}
	if gptcontract.EvidenceFingerprint(card.CardKey) != task.AttributedCardDigest {
		return "attribution_card_changed"
	}
	if reported := gptcontract.EvidenceFingerprint(result.CardKey); reported != task.AttributedCardDigest {
		return "result_card_mismatch"
	}
	if gptcontract.EvidenceFingerprint(result.Email) != task.AttributedEmailDigest {
		return "result_email_mismatch"
	}
	return ""
}

// dispatch 按上游状态分流：可交付落账；待核验 / 失败 / 未知转人工；中间态继续轮询。
// 状态分类口径以 contract/merchant.go 的 IsInProgress / NeedsManualReview 为准，
// 应用层不另行罗列中间态状态串。
func (s *PollService) dispatch(task *gptdomain.Task, result gptcontract.Result, now time.Time) error {
	switch {
	case result.IsDeliverable():
		return s.Settle(task.ID, uint64(task.AttemptNo), result)

	case result.Status == gptcontract.MerchantStatusSuccess:
		// 成功但支付未确认：不得落账，转人工核实，不按失败退款或重复充值。
		return s.markReview(task, "success_unconfirmed", result.UpstreamUUID, now)

	case result.Status == gptcontract.MerchantStatusPendingVerification:
		if result.VerificationState == verificationStateNeedsAttention ||
			result.VerificationState == verificationStateFailed {
			return s.markReview(task, "verification:"+result.VerificationState, result.UpstreamUUID, now)
		}
		// 仍在自动核验：processing → verification 停留，继续轮询。
		if task.Status == gptdomain.StatusProcessing {
			_, _ = s.store.Claim(task.ID, task.Version, gptdomain.StatusProcessing, gptdomain.StatusVerification, now)
		}
		return nil

	case result.IsInProgress():
		return nil

	case result.NeedsManualReview():
		reason := "unknown:" + result.Status
		if result.Status == gptcontract.MerchantStatusFailed {
			reason = "failed:" + strings.TrimSpace(result.FailureReason)
		}
		return s.markReview(task, reason, result.UpstreamUUID, now)

	default:
		return s.markReview(task, "unknown:"+result.Status, result.UpstreamUUID, now)
	}
}

// RecordReview 登记后台人工复核结论；任务不存在、已终态或原因为空时拒绝。
func (s *PollService) RecordReview(taskID uint, reason, evidenceRef, operator string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ErrReviewInvalid
	}
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return ErrReviewInvalid
	}
	if gptdomain.IsTerminalReview(task.Status) {
		return ErrReviewInvalid
	}
	now := s.now().UTC()
	ok, err := s.store.RecordAdminReview(taskID, reason, evidenceRef, operator, now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrReviewInvalid
	}
	return nil
}

func (s *PollService) markReview(task *gptdomain.Task, reason, evidenceRef string, now time.Time) error {
	ok, err := s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo, reason, evidenceRef, now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrSettleConflict
	}
	return nil
}

// pollEgress 按商户归集查询额度出口；未绑定商户时归默认出口。
func pollEgress(task *gptdomain.Task) string {
	if task.MerchantID != nil {
		return fmt.Sprintf("merchant-%d", *task.MerchantID)
	}
	return "merchant-default"
}

// matchResultByUUID 按上游 UUID 匹配结果；重复项只取首条，未知 / 缺项返回 nil，绝不串单。
func matchResultByUUID(results []gptcontract.Result, uuid string) *gptcontract.Result {
	for i := range results {
		item := results[i]
		if strings.TrimSpace(item.UpstreamUUID) == uuid {
			return &item
		}
	}
	return nil
}

func (s *PollService) alert(kind string, task *gptdomain.Task, detail string) {
	if s.alerts == nil || task == nil {
		return
	}
	s.alerts.AlertRecharge(kind, task.ID, task.AttemptNo, detail)
}
