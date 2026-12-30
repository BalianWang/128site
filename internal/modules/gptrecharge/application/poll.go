package application

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/logger"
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
	verificationStatePending        = "pending"
	verificationStateChecking       = "checking"
	verificationStateNeedsAttention = "needs_attention"
	verificationStateFailed         = "failed"
)

// verificationSubstateWhitelist 是核验子状态受控取值集合；其余取值一律按无法识别转人工。
var verificationSubstateWhitelist = []string{
	verificationStatePending,
	verificationStateChecking,
	verificationStateNeedsAttention,
	verificationStateFailed,
}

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
	// Sessions 会话凭据端口；仅用于查询结局后的兜底擦除。未注入时降级到
	// Store.EraseSessionByOrderID（订单维度幂等擦除），与提交链路双路口径一致。
	Sessions gptcontract.SessionCredentialSource
	// Reader 订单快照读取端口，用于按 SKU 解析真实 / Mock 通道；未注入（测试或
	// 异常装配）且 UUID 无 Mock 前缀时降级为 unknown 出口，不阻断只读轮询。
	Reader gptcontract.OrderSnapshotReader
	Now    func() time.Time
}

// PollService 按任务查询上游商户结果，并把可交付结果原子落账；不确定结果转人工复核。
type PollService struct {
	store    gptcontract.Store
	merchant gptcontract.Merchant
	cards    gptcontract.RechargeCardSource
	gate     RechargeSlotGate
	alerts   gptcontract.AlertSink
	sessions gptcontract.SessionCredentialSource
	reader   gptcontract.OrderSnapshotReader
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
		sessions: opts.Sessions,
		reader:   opts.Reader,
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
	// 轮询不写熔断，但商户槽仍按通道隔离：Mock 前缀（即使快照失败）或 MOCK001 快照
	// 走 mock 槽；读取端口缺失 / 快照失败且无前缀时归 unknown 槽。失败只告警并继续
	// 只读查询（UUID 前缀仍可被路由识别），不改变在途状态。
	channel, _, channelErr := resolveTaskChannel(s.reader, task.ParentOrderID, strings.TrimSpace(*task.UpstreamUUID))
	if channelErr != nil {
		s.alert(alertTaskChannelUnavailable, task, "channel=unknown;reason=order_snapshot_unavailable")
	}
	slot, err := s.gate.TakeMerchantSlot(ctx, merchantEgress(channel, task.MerchantID))
	if err != nil || !slot {
		_, _ = s.store.ScheduleNextAction(task.ID, task.Version, now.Add(queryInitialDelay), now)
		return nil
	}

	results, err := s.merchant.Query(ctx, []string{strings.TrimSpace(*task.UpstreamUUID)})
	if err != nil {
		s.alert("query_failed", task, gptcontract.SafeErrorDetail(err))
		return err
	}

	uuid := strings.TrimSpace(*task.UpstreamUUID)
	matched := make([]gptcontract.Result, 0, len(results))
	for i := range results {
		if strings.TrimSpace(results[i].UpstreamUUID) == uuid {
			matched = append(matched, results[i])
		}
	}
	if len(matched) == 0 {
		// 漏项：上游未回该单，保持在途，等待下一轮查询。
		return nil
	}
	// 同 UUID 多条结论不一致：不按到达顺序择一核销，转人工核对（缺陷 21）。
	result, conflict := pickConsistentResult(matched)
	if conflict {
		return s.markReviewErase(ctx, task, "result_conflict", uuid, now)
	}
	return s.dispatch(ctx, task, result, now)
}

// ApplyResults 按**请求侧白名单**分流批量查询结果（缺陷 21）。
//
// 响应只能推进本批实际请求过的任务：expected 是请求方按 (UUID, 任务 ID, 乐观版本,
// 代次, 商户) 给出的期望，响应里的 UUID 不在其中即视为串单 / 迟到回包，只告警不推进，
// 绝不做全局 UUID 反查。同一 UUID 出现多条且结论不一致时整条转人工，不按到达顺序取
// 首条——否则"成败"取决于上游结果顺序。漏项保持原状，由下一轮继续查询。
func (s *PollService) ApplyResults(ctx context.Context, expected []gptcontract.QueryExpectation, results []gptcontract.Result) error {
	now := s.now().UTC()
	allow := make(map[string]gptcontract.QueryExpectation, len(expected))
	for _, exp := range expected {
		uuid := strings.TrimSpace(exp.UUID)
		if uuid == "" {
			continue
		}
		allow[uuid] = exp
	}

	grouped := make(map[string][]gptcontract.Result, len(results))
	order := make([]string, 0, len(results))
	for i := range results {
		uuid := strings.TrimSpace(results[i].UpstreamUUID)
		if uuid == "" {
			// 无 UUID 的结果无法归属任何单据，直接丢弃。
			continue
		}
		results[i].UpstreamUUID = uuid
		if _, ok := grouped[uuid]; !ok {
			order = append(order, uuid)
		}
		grouped[uuid] = append(grouped[uuid], results[i])
	}

	for _, uuid := range order {
		exp, requested := allow[uuid]
		if !requested {
			s.alert("result_unrequested", nil, uuid)
			continue
		}
		result, conflict := pickConsistentResult(grouped[uuid])
		if conflict {
			s.conflictToReview(ctx, exp, "result_conflict", now)
			continue
		}
		task, err := s.store.GetTaskByID(exp.TaskID)
		if err != nil {
			s.alert("apply_lookup_failed", nil, gptcontract.SafeErrorDetail(err))
			continue
		}
		if !batchResultAppliesToTask(task, exp, uuid) {
			s.alert("result_stale_batch", task, uuid)
			continue
		}
		if err := s.dispatch(ctx, task, result, now); err != nil {
			s.alert("apply_dispatch_failed", task, gptcontract.SafeErrorDetail(err))
		}
	}
	return nil
}

// batchResultAppliesToTask 复核响应命中的任务是否就是本批请求的同一张单：
// UUID 未被改写、代次未推进、商户一致、状态仍在途、未冻结。任一不符即不得推进。
func batchResultAppliesToTask(task *gptdomain.Task, exp gptcontract.QueryExpectation, uuid string) bool {
	if task == nil || task.ID != exp.TaskID || task.FrozenReason != "" {
		return false
	}
	if task.UpstreamUUID == nil || strings.TrimSpace(*task.UpstreamUUID) != uuid {
		return false
	}
	if task.AttemptNo != exp.AttemptNo {
		return false
	}
	merchantID := uint(0)
	if task.MerchantID != nil {
		merchantID = *task.MerchantID
	}
	if merchantID != exp.MerchantID {
		return false
	}
	return task.Status == gptdomain.StatusProcessing || task.Status == gptdomain.StatusVerification
}

// conflictToReview 把结论冲突的一批结果转人工：按请求侧版本 / 代次做 CAS，
// 不落账、不换卡、不重发；CAS 未命中说明任务已被并发推进，交由那一轮负责。
// CAS 命中后与单笔冲突走同一擦除口径（manual_review），不保留残留会话凭据。
func (s *PollService) conflictToReview(ctx context.Context, exp gptcontract.QueryExpectation, reason string, now time.Time) {
	task, err := s.store.GetTaskByID(exp.TaskID)
	if err != nil {
		s.alert("apply_lookup_failed", nil, gptcontract.SafeErrorDetail(err))
		return
	}
	ok, err := s.store.MarkReviewAfterQuery(exp.TaskID, exp.Version, exp.AttemptNo, reason, gptcontract.EvidenceMerchantQuery, now)
	if err != nil || !ok {
		s.alert("apply_review_failed", nil, reason)
		return
	}
	logManualReviewEntered(exp.TaskID, exp.AttemptNo, reason)
	s.eraseBoundSession(ctx, task, gptdomain.EraseReasonManualReview)
}

// pickConsistentResult 归并同一 UUID 的多条结果：结论完全一致时取首条，
// 任一字段结论不一致即判定冲突（conflict=true），调用方不得按顺序择一核销。
func pickConsistentResult(results []gptcontract.Result) (gptcontract.Result, bool) {
	if len(results) == 0 {
		return gptcontract.Result{}, true
	}
	first := results[0]
	for _, other := range results[1:] {
		if resultSignature(other) != resultSignature(first) {
			return gptcontract.Result{}, true
		}
	}
	return first, false
}

// resultSignature 是判断"同 UUID 两条结果是否同一结论"的事实指纹。
//
// 状态按上游**原值**（连首尾空白也不吞）参与比较，与 dispatch / IsDeliverable 的严格比较
// 保持同一套语义：旧实现这里做 ToLower 归一，于是 "success" 与 "SUCCESS" 被当成同一
// 结论、直接取首条去派发，而派发按原值严格比较——同 UUID 两条回包倒序后一条会交付、
// 一条转人工（缺陷 N16）。大小写不一致本身就是上游事实冲突，必须待核而非择一。
//
// 重试链字段（批次号 / 尝试序号）同样是结果事实：同一 UUID 落在两个重试批次上说明上游
// 对同一单给出了互相矛盾的重试记录，一并纳入指纹，不一致即冲突。
//
// 所有字段都按**原值**入指纹（连首尾空白也不吞）：只要判重比派发宽一点，就又会回到
// "先到哪条决定结论"。例如判重喂 TrimSpace、派发用逐字比较时，"success" 与 "success "
// 会被判成同一结论后取首条——正序交付、倒序转人工。判重只允许与派发严格同等或更严；
// 空白 / 大小写这类上游脏值一律按冲突转人工待核，不择一。
func resultSignature(r gptcontract.Result) string {
	return strings.Join([]string{
		r.Status,
		fmt.Sprintf("%t", r.PaymentConfirmed),
		r.VerificationState,
		r.FailureReason,
		r.OrderType,
		r.PlanType,
		r.CardKey,
		r.Email,
		r.RetryBatchNo,
		strconv.Itoa(r.RetryAttempt),
	}, "|")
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
		// 卡被隔离不是"查不到卡"：它是待人工处置的事实，必须登记复核而不是
		// 走普通查卡失败（否则隔离会被当成库存缺失反复重试，缺陷 N14）。
		if errors.Is(err, gptcontract.ErrReservedCardQuarantined) {
			s.alert("card_quarantined", task, gptcontract.SafeErrorDetail(err))
			s.markReviewSettle(task, "reserved_card_quarantined", now)
			return ErrSettleNoCard
		}
		s.alert("card_lookup_failed", task, gptcontract.SafeErrorDetail(err))
		return err
	}
	if card.CardID == 0 {
		// 无预留卡：登记人工复核原因，避免无意义重复轮询。
		s.alert("settle_no_card", task, "reserved card missing")
		s.markReviewSettle(task, "reserved_card_missing", now)
		return ErrSettleNoCard
	}
	switch strings.TrimSpace(result.CardKey) {
	case "":
		// 回包缺卡密钥：证据不足，转人工核对，不按成功落账。
		s.alert("card_key_missing", task, "result card key empty")
		s.markReviewSettle(task, "card_key_missing", now)
		return ErrSettleEvidenceMismatch
	case card.CardKey:
	default:
		s.alert("card_key_mismatch", task, "result card key does not match reserved card")
		s.markReviewSettle(task, "card_key_mismatch", now)
		return ErrSettleEvidenceMismatch
	}

	// 归属复核：受理快照必须能证明"这次核销的卡、目标、套餐、代次"与受理事实一致。
	// 任一不符 / 缺失即视为不可证明归属，冻结待核，不换卡、不自动重发（缺陷 15）。
	if reason := settleAttributionGap(task, card, result); reason != "" {
		s.alert("settle_attribution_mismatch", task, reason)
		s.markReviewSettle(task, reason, now)
		return ErrSettleEvidenceMismatch
	}

	ok, err := s.store.Settle(task.ID, task.Version, task.AttemptNo, result, now)
	if err != nil {
		if errors.Is(err, gptcontract.ErrSettleConflict) {
			// 事务已整体回滚（卡未核销、无交付、父子单未推进）：按可重查的冲突上报。
			s.alert("settle_conflict", task, gptcontract.SafeErrorDetail(err))
			return ErrSettleConflict
		}
		s.alert("settle_failed", task, gptcontract.SafeErrorDetail(err))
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

// dispatch 按上游状态两级分流：先读一级 status，仅 pending_verification 再读核验子状态。
// 可交付落账；待核验继续轮询；其余转人工。状态分类口径以 contract/merchant.go 的
// IsDeliverable / IsInProgress 为准，应用层不另行罗列中间态状态串。
//
// 两种 payment_confirmed 都不单独决定去向：success 但未确认转人工，pending_verification
// 完全由核验子状态分流。待核验与轮询期间不退款、不重充、不放卡、不核销。
func (s *PollService) dispatch(ctx context.Context, task *gptdomain.Task, result gptcontract.Result, now time.Time) error {
	logger.Infow(eventQueryVerified,
		"task_id", task.ID,
		"status", result.Status,
		"verification_state", result.VerificationState)
	switch {
	case result.IsDeliverable():
		if err := s.Settle(task.ID, uint64(task.AttemptNo), result); err != nil {
			return err
		}
		// 明确成功结局：兜底擦除绑定会话凭据（consumed）；擦除是善后动作，失败只告警。
		s.eraseBoundSession(ctx, task, gptdomain.EraseReasonConsumed)
		return nil

	case result.Status == gptcontract.MerchantStatusSuccess:
		// 成功但支付未确认：含义不明，冻结人工；不退款、不重充、不放卡。
		return s.markReviewErase(ctx, task, "verification_ambiguous", result.UpstreamUUID, now)

	case result.Status == gptcontract.MerchantStatusPendingVerification:
		return s.dispatchPendingVerification(ctx, task, result, now)

	case result.IsInProgress():
		// 排队 / 处理 / 核验中：继续轮询，不改任务事实、不放卡、不退款。
		return nil

	case result.Status == gptcontract.MerchantStatusFailed:
		return s.dispatchFailed(ctx, task, result, now)

	default:
		return s.markReviewErase(ctx, task, "unknown:"+gptcontract.UpstreamStatusToken(result.Status), result.UpstreamUUID, now)
	}
}

// dispatchPendingVerification 按核验子状态分流：pending / checking 继续查询原单并退避；
// needs_attention / failed / 缺失 / 无法识别一律转人工核实。本分支不看 payment_confirmed。
func (s *PollService) dispatchPendingVerification(ctx context.Context, task *gptdomain.Task, result gptcontract.Result, now time.Time) error {
	switch result.VerificationState {
	case verificationStatePending, verificationStateChecking:
		// 仍在自动核验：processing → verification 停留，继续轮询；无其他副作用。
		if task.Status == gptdomain.StatusProcessing {
			_, _ = s.store.Claim(task.ID, task.Version, gptdomain.StatusProcessing, gptdomain.StatusVerification, now)
		}
		return nil
	default:
		// 受控集合之外的取值（含空串、拼写变体）按无法识别转人工；原文不进冻结原因。
		token := gptcontract.UpstreamEnumToken(result.VerificationState, verificationSubstateWhitelist, gptcontract.UpstreamTokenUnrecognized)
		return s.markReviewErase(ctx, task, "verification:"+token, result.UpstreamUUID, now)
	}
}

// dispatchFailed 上游明确失败：落证据转人工；卡按失败分类处置——仅卡不可用类隔离，
// 其余保持预占。不自动退款、不自动换卡；退款只能由财务 BeginRefund 裁决后发起。
//
// 查询回执没有受控 HTTP 状态与业务码字段，failure_reason 只是自由文本；其中的数字
// 不参与分类（B03），一律按未决冻结。可恢复 / 可裁决类别只能来自提交回执的受控证据。
func (s *PollService) dispatchFailed(ctx context.Context, task *gptdomain.Task, result gptcontract.Result, now time.Time) error {
	class := gptdomain.ClassifyUpstreamFailure(0, 0)
	if class.CardRule() == gptdomain.CardIsolate {
		s.isolateReservedCard(task)
	}
	reason, evidenceRef := failedReviewFacts(class, result)
	return s.markReviewErase(ctx, task, reason, evidenceRef, now)
}

// failedReviewFacts 产出查询失败转人工的冻结原因与证据引用。
//
// 可恢复 / 可裁决类别（业务拒绝 / 卡不可用 / 协议错误 / 会话过期）的 frozen_reason 逐字写
// "failure_<class>"，与提交侧同一字符串；失败指纹只进事件证据引用，不粘进 frozen_reason。
// 其余不可裁决类别保持 "upstream_failed:<受控 token>"。注意：会话过期类只取得补交恢复资格，
// 不进入退款裁决白名单（RefundDecisionEligibleReason 仍只认 business_rejected / card_unusable / protocol）。
func failedReviewFacts(class gptdomain.FailureClass, result gptcontract.Result) (reason, evidenceRef string) {
	token := gptcontract.UpstreamFailureReasonToken(result.FailureReason)
	evidenceRef = result.UpstreamUUID
	switch class {
	case gptdomain.FailureBusinessRejected, gptdomain.FailureCardUnusable, gptdomain.FailureProtocol,
		gptdomain.FailureSessionExpired:
		reason = "failure_" + string(class)
		if token != "" && token != gptcontract.UpstreamTokenUnspecified {
			evidenceRef = result.UpstreamUUID + "|query_failed:" + token
		}
	default:
		reason = "upstream_failed:" + token
	}
	return
}

// isolateReservedCard 把本子单预留卡标记为风险隔离；端口缺失、无卡或卡已不持有本子单时
// 只告警，不阻断失败留证（冻结事实已落库，卡隔离由人工跟进）。
func (s *PollService) isolateReservedCard(task *gptdomain.Task) {
	if s.cards == nil || task.ChildOrderID == 0 {
		return
	}
	card, err := s.cards.ReservedRechargeCard(task.ChildOrderID)
	if err != nil {
		s.alert("card_isolate_failed", task, gptcontract.SafeErrorDetail(err))
		return
	}
	if card.CardID == 0 {
		return
	}
	if err := s.cards.IsolateReservedCard(task.ChildOrderID, card.CardID); err != nil {
		s.alert("card_isolate_failed", task, "reserved card quarantine failed")
	}
}

// markReviewErase 转人工并在 CAS 命中后兜底擦除绑定会话（manual_review）；CAS 未命中
// 说明任务已被并发推进，不重复擦除。
func (s *PollService) markReviewErase(ctx context.Context, task *gptdomain.Task, reason, evidenceRef string, now time.Time) error {
	err := s.markReview(task, reason, evidenceRef, now)
	if err == nil {
		s.eraseBoundSession(ctx, task, gptdomain.EraseReasonManualReview)
	}
	return err
}

// eraseBoundSession 查询结局后的兜底擦除：仅当绑定会话密文仍非空时执行。
// 会话行缺失 / 已擦除 / 密文已清空为 no-op；擦除失败只告警，不回滚已落的结局事实。
func (s *PollService) eraseBoundSession(ctx context.Context, task *gptdomain.Task, reason string) {
	if task == nil || task.ParentOrderID == nil {
		return
	}
	session, err := s.store.GetSessionByOrderID(*task.ParentOrderID)
	if err != nil {
		s.alert("session_erase_failed", task, "session lookup failed")
		return
	}
	if session == nil || strings.TrimSpace(session.PayloadCiphertext) == "" {
		return
	}
	if s.sessions != nil {
		if err := s.sessions.EraseAfterSubmit(ctx, session.ID, reason); err != nil {
			s.alert("session_erase_failed", task, "erase after query failed")
		} else {
			s.logSessionErased(session.ID, orderIDOf(task), reason)
		}
		return
	}
	if _, err := s.store.EraseSessionByOrderID(*task.ParentOrderID, reason, s.now()); err != nil {
		s.alert("session_erase_failed", task, "erase after query failed")
	} else {
		s.logSessionErased(session.ID, orderIDOf(task), reason)
	}
}

// logSessionErased 按擦除原因记录会话结局事件：已消费（受理 / 落账）记 consumed，
// 其余记 erased；只带受控标识，不携带凭据原文。
func (s *PollService) logSessionErased(sessionID, orderID uint, reason string) {
	if reason == gptdomain.EraseReasonConsumed {
		logger.Infow(eventSessionConsumed,
			"session_id", sessionID,
			"order_id", orderID)
		return
	}
	logger.Infow(eventSessionErased,
		"session_id", sessionID,
		"order_id", orderID,
		"reason", reason)
}

// ErrRequeryNotAllowed 该任务没有可补查的原请求（未外发 / 无 UUID），只能走授权或回收流程。
var ErrRequeryNotAllowed = errors.New("recharge requery not allowed")

// Requery 后台人工补查：只查**原请求**（同一上游 UUID），只留证据，绝不落账（缺陷 22）。
//
// 转人工 / 冻结的任务此前完全查不了，拿不到"上游是否建单"的关键事实；这里放开
// 只读补查，但不推进任何状态：成功结果不自动结算（人工复核仍需裁决），失败 / 未知
// 结果只记证据。未外发（无上游 UUID）的任务一律拒绝——那种任务应走授权回收，
// 补查无意义且会凭空造外呼。未证实未建单且未耗卡前，换号 / 退款 / 放卡仍由各自
// 端口的前置条件拒绝，不靠这里放行。
func (s *PollService) Requery(ctx context.Context, taskID uint, attempt uint64) (gptcontract.RequeryConclusion, error) {
	now := s.now().UTC()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return gptcontract.RequeryConclusion{}, err
	}
	if task == nil {
		return gptcontract.RequeryConclusion{}, ErrPollNotReady
	}
	if uint64(task.AttemptNo) != attempt {
		return gptcontract.RequeryConclusion{}, ErrStaleAttempt
	}
	uuid := ""
	if task.UpstreamUUID != nil {
		uuid = strings.TrimSpace(*task.UpstreamUUID)
	}
	if uuid == "" {
		// 冻结先赢（冲正 / 收款冲突 / 人工复核抢在受理回包之前）时，受理回执只能落成迟到
		// 证据，任务上的 upstream_uuid 永远是空；这类任务此前直接判"无原请求"、彻底没有
		// 只读核查入口（缺陷 N08）。按本代次找回证据里的原请求标识再补查，仍不落账。
		late, err := s.store.LatestLateAccepted(task.ID, task.AttemptNo)
		if err != nil {
			return gptcontract.RequeryConclusion{}, ErrPollNotReady
		}
		if late == "" {
			return gptcontract.RequeryConclusion{}, ErrRequeryNotAllowed
		}
		uuid = late
	}
	if task.Status != gptdomain.StatusProcessing && task.Status != gptdomain.StatusVerification &&
		task.Status != gptdomain.StatusManualReview {
		return gptcontract.RequeryConclusion{}, ErrPollNotReady
	}
	// 额度闸门与单笔查询同口径：缺失 / 不足一律不外呼。
	if s.gate == nil {
		return gptcontract.RequeryConclusion{}, ErrPollNotReady
	}
	// 人工补查同样按通道选择槽位；迟到证据恢复出的 Mock 前缀 UUID 优先于快照。
	channel, _, channelErr := resolveTaskChannel(s.reader, task.ParentOrderID, uuid)
	if channelErr != nil {
		s.alert(alertTaskChannelUnavailable, task, "channel=unknown;reason=order_snapshot_unavailable")
	}
	slot, err := s.gate.TakeMerchantSlot(ctx, merchantEgress(channel, task.MerchantID))
	if err != nil || !slot {
		return gptcontract.RequeryConclusion{}, ErrRequeryNotAllowed
	}
	results, err := s.merchant.Query(ctx, []string{uuid})
	if err != nil {
		s.alert("requery_failed", task, gptcontract.SafeErrorDetail(err))
		return gptcontract.RequeryConclusion{}, err
	}
	matched := make([]gptcontract.Result, 0, len(results))
	for i := range results {
		if strings.TrimSpace(results[i].UpstreamUUID) == uuid {
			matched = append(matched, results[i])
		}
	}
	conclusion := gptcontract.RequeryConclusion{
		Outcome:   gptcontract.RequeryOutcomeNotFound,
		AttemptNo: task.AttemptNo,
		At:        now,
	}
	if len(matched) > 0 {
		result, conflict := pickConsistentResult(matched)
		if conflict {
			conclusion.Outcome = gptcontract.RequeryOutcomeConflict
			s.alert("requery_conflict", task, uuid)
		} else {
			conclusion.Status = gptcontract.UpstreamStatusToken(result.Status)
			conclusion.Outcome = gptcontract.RequeryOutcomeUpstreamStatus
			if result.IsDeliverable() {
				// 明确标记"上游称成功但未落账"，供人工复核裁决。
				conclusion.Outcome = gptcontract.RequeryOutcomeUpstreamSucceeded
			}
		}
	}
	detail := conclusion.Detail()
	if err := s.store.RecordRequeryEvidence(task.ID, task.AttemptNo, detail, now); err != nil {
		return gptcontract.RequeryConclusion{}, err
	}
	s.alert("manual_requery", task, detail)
	return conclusion, nil
}

// LatestRequery 回读任务最近一次只读补查的脱敏结论（详情页刷新后仍要能看到）；
// 没有留痕或留痕无法还原时 ok=false，前端不显示任何结论。
func (s *PollService) LatestRequery(taskID uint) (gptcontract.RequeryConclusion, bool, error) {
	event, err := s.store.LatestRequeryEvidence(taskID)
	if err != nil || event == nil {
		return gptcontract.RequeryConclusion{}, false, err
	}
	conclusion, ok := gptcontract.RequeryConclusionFromDetail(event.EvidenceRef, event.AttemptNo, event.At)
	if !ok {
		return gptcontract.RequeryConclusion{}, false, nil
	}
	return conclusion, true, nil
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

// ErrDecisionInvalid 退款裁决证据不全、任务不存在 / 终态、非失败冻结或收款行不匹配。
var ErrDecisionInvalid = gptcontract.ErrRefundDecisionInvalid

// RecordRefundDecision 登记一条可退款裁决：仅对白名单内的明确失败冻结受理（业务拒绝 /
// 卡不可用 / 协议错误），绑定收款行、版本、代次与当前冻结原因；普通备注、未知结果、待核验、
// 归属 / 冲突 / 冲正或其它冻结一律拒绝。裁决不解除其它冻结，也不授予再次履约权限。
func (s *PollService) RecordRefundDecision(taskID, receiptID uint, evidenceRef, operator string) error {
	evidenceRef = strings.TrimSpace(evidenceRef)
	operator = strings.TrimSpace(operator)
	if taskID == 0 || receiptID == 0 || evidenceRef == "" || operator == "" {
		return ErrDecisionInvalid
	}
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return err
	}
	if task == nil || gptdomain.IsTerminalReview(task.Status) {
		return ErrDecisionInvalid
	}
	// 资格两元判定：冻结原因 + 同尝试受控失败证据。failure_upstream 必须有同尝试 4xx 且
	// 业务码 ∈ {40022, 40012}；证据缺失 / 属于其它尝试 / 其它原因一律不具资格。
	evidence, err := s.store.LatestDefiniteFailureEvidence(task.ID, task.AttemptNo)
	if err != nil {
		return err
	}
	evidenceSnapshot := gptdomain.FailureEvidence{AttemptNo: task.AttemptNo}
	if evidence != nil {
		evidenceSnapshot = *evidence
	}
	if verdict := gptdomain.RefundDecisionEligibility(task.FrozenReason, task.AttemptNo, evidenceSnapshot); !verdict.Eligible {
		return ErrDecisionInvalid
	}
	parentID := uint(0)
	if task.ParentOrderID != nil {
		parentID = *task.ParentOrderID
	}
	receipts, err := s.store.ListReceiptsByOrderID(parentID)
	if err != nil {
		return err
	}
	var matched *gptdomain.Receipt
	for _, r := range receipts {
		if r != nil && r.ID == receiptID {
			matched = r
			break
		}
	}
	if matched == nil || matched.Disposition != gptdomain.ReceiptDispositionAttributed {
		return ErrDecisionInvalid
	}
	now := s.now().UTC()
	ok, err := s.store.RecordRefundDecision(task, receiptID, evidenceRef, operator, now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDecisionInvalid
	}
	logger.Infow(eventRefundRecorded,
		"receipt_id", receiptID,
		"order_id", parentID,
		"amount", matched.Amount.String())
	return nil
}

// markReviewSettle 落账路径内联转人工：CAS 命中后登记 manual_review_entered；
// CAS 未命中（并发推进）不重复登记，交由那一轮负责。
func (s *PollService) markReviewSettle(task *gptdomain.Task, reason string, now time.Time) {
	ok, err := s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
		reason, gptcontract.EvidenceMerchantQuery, now)
	if err != nil || !ok {
		return
	}
	logManualReviewEntered(task.ID, task.AttemptNo, reason)
}

func (s *PollService) markReview(task *gptdomain.Task, reason, evidenceRef string, now time.Time) error {
	ok, err := s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo, reason, evidenceRef, now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrSettleConflict
	}
	logManualReviewEntered(task.ID, task.AttemptNo, reason)
	return nil
}

// alert 上报异常；批级异常（无具体任务，如未请求的 UUID）以 id=0 / attempt=0 上报，
// 不静默丢弃。
func (s *PollService) alert(kind string, task *gptdomain.Task, detail string) {
	if s.alerts == nil {
		return
	}
	id, attempt := uint(0), 0
	if task != nil {
		id, attempt = task.ID, task.AttemptNo
	}
	s.alerts.AlertRecharge(kind, id, attempt, detail)
}
