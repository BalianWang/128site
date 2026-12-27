package refund

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	fulfillmentcontract "github.com/dujiao-next/internal/modules/fulfillment/contract"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	settingscontract "github.com/dujiao-next/internal/modules/settings/contract"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

// rechargePaymentReader 只读收款行绑定的该笔支付快照；禁止汇总整单其他支付。
type rechargePaymentReader interface {
	GetByID(id uint) (*paymentdomain.Payment, error)
}

// refundPaymentsTx 是订单事务暴露的支付只读端口（可选断言，不扩大 Transaction 契约）。
type refundPaymentsTx interface {
	Payments() ordercontract.PaymentReader
}

// rechargeSecretsTx / refundFulfillmentsTx 是退款事务工作单元暴露的窄端口：退款落账要在
// 同一事务内释放未耗预留卡，并确认该子单确实没有交付记录。
type rechargeSecretsTx interface {
	RechargeSecrets() cardsecretcontract.RechargeRepository
}

type refundFulfillmentsTx interface {
	Fulfillments() fulfillmentcontract.Store
}

// RechargeRefundOptions 充值专用原路退款编排服务的构造参数。
type RechargeRefundOptions struct {
	OrderStore ordercontract.Store
	Payments   rechargePaymentReader
	Settings   *settingsapp.Service
	// Sessions 退款认领成功后尽力而为擦除绑定会话的窄端口；nil 表示未装配，跳过擦除。
	Sessions gptcontract.SessionEraser
	Now      func() time.Time
}

// RechargeRefundService 编排充值订单的财务审核、原路退款、外部冲正登记与未决退款解冻。
// 首发仅全额退款；不调用自动打款，渠道办理由财务在易支付后台完成后凭凭证落账。
type RechargeRefundService struct {
	orderStore ordercontract.Store
	payments   rechargePaymentReader
	settings   *settingsapp.Service
	sessions   gptcontract.SessionEraser
	now        func() time.Time
	// fallbackWarn 只告警一次"未装配事务内支付读取"，避免每次退款都刷日志。
	fallbackWarn sync.Once
}

// NewRechargeRefundService 构造充值退款编排服务。
func NewRechargeRefundService(opts RechargeRefundOptions) *RechargeRefundService {
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	return &RechargeRefundService{
		orderStore: opts.OrderStore,
		payments:   opts.Payments,
		settings:   opts.Settings,
		sessions:   opts.Sessions,
		now:        now,
	}
}

// BeginRefund 锁内认领收款行退款，生成稳定唯一的本地退款请求号，任务进入 refund_pending。
// 异常款只锁该收款行，不以原订单可退为条件，也不改动有效任务与预留卡。
func (s *RechargeRefundService) BeginRefund(receiptID, adminID uint) (string, error) {
	if receiptID == 0 || adminID == 0 {
		return "", gptcontract.ErrRefundNotFound
	}
	now := s.now()
	// 退款时间窗配置在事务外取一次：settings 服务读的是另一条连接，
	// 放进事务里同样会在单连接池下自锁（缺陷 N15 / R03）。
	refundCfg := s.refundConfig()
	var requestNo string
	var task *gptdomain.Task

	err := s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return gptcontract.ErrRefundTxAdapterMissing
		}
		rs := rechargePort.Recharge()

		receipt, err := rs.GetReceiptByIDForUpdate(receiptID)
		if err != nil {
			return err
		}
		if receipt == nil {
			return gptcontract.ErrRefundNotFound
		}
		if err := s.assertClaimable(receipt); err != nil {
			return err
		}

		// 累计退款额度跨收款行求和，必须先锁父单：同父单的并发 BeginRefund 在此串行，
		// 后到者读到的"已退 + 在途"才包含先到者刚提交的认领。只锁收款行不够——两条
		// 收款行各自被锁时，双方都可能看到对方尚未落库的 refund_request_no 为空。
		var parentOrder *orderdomain.Order
		if parentOrderID := safeUint(receipt.OrderID); parentOrderID != 0 {
			parentOrder, err = tx.Orders().GetByIDForUpdate(parentOrderID)
			if err != nil {
				return err
			}
		}

		// 退款边界 = 本收款行自己的实收 + 商户 + 原流水：本次金额以本行实收为上限，
		// 同一收款行最多全退一次（认领 CAS 的 refund_request_no IS NULL 保证）。
		// 跨行只保留"整单总退款不超过整单实收"这一条总量不变量——旧实现把同父单
		// 已退 / 在途累加后与**单行**实收比较，先退正常款后另一笔重复实收就再也退不出去。
		principal, gross, _, _, err := s.refundAmountsFor(s.paymentReader(tx), receipt)
		if err != nil {
			return err
		}
		if principal.Decimal.GreaterThan(receipt.Amount.Decimal) ||
			gross.Decimal.GreaterThan(receipt.Amount.Decimal) {
			return gptcontract.ErrRefundNotEligible
		}
		orderReceiptsGross, err := s.receiptGrossOfOrder(rs, safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		refundedGross, err := s.refundedGross(tx.Orders(), safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		inFlightGross, err := s.inFlightRefundGross(rs, safeUint(receipt.OrderID), receipt.ID)
		if err != nil {
			return err
		}
		if refundedGross.Add(inFlightGross).Add(gross.Decimal).GreaterThan(orderReceiptsGross) {
			return gptcontract.ErrRefundNotEligible
		}

		operator := strconv.FormatUint(uint64(adminID), 10)
		requestNo, err = newRechargeRefundRequestNo(receipt.ID)
		if err != nil {
			return err
		}
		claimed, err := rs.ClaimReceiptRefund(receipt, requestNo, operator, adminID, now)
		if err != nil {
			return err
		}
		if !claimed {
			return gptcontract.ErrRefundAlreadyPending
		}

		order := parentOrder
		// 异常款不冲订单、不动任务；仅已归属正常实收进入退款审核链路。
		if receipt.Disposition == gptdomain.ReceiptDispositionAttributed {
			task, err = rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
			if err != nil {
				return err
			}
			if task == nil {
				return gptcontract.ErrRefundNotEligible
			}
			if order == nil || order.BizType != constants.FulfillmentTypeGPTRecharge || order.PaidAt == nil {
				return gptcontract.ErrRefundNotEligible
			}
			if windowExpired(order, refundCfg, now) {
				return ErrOrderRefundExpired
			}
			advanced, err := s.advanceRefundAfterEligibility(rs, task, receipt.ID, operator, now)
			if err != nil {
				return err
			}
			if !advanced {
				return gptcontract.ErrRefundNotEligible
			}
		}
		logger.Infow("gpt_recharge_refund_claimed",
			"order_no", orderNoOrFallback(order),
			"task_id", taskIDOrZero(task),
			"receipt_id", receipt.ID,
			"trade_no", receipt.ChannelTradeNo,
		)
		return nil
	})
	if err != nil {
		return "", err
	}
	// 退款认领已随事务提交：此后再尽力而为擦除绑定会话。擦除失败不回滚退款事务、
	// 不影响已落账的认领结果（密文清理是善后，不是账务事实）。会话按父单 ID 绑定。
	if s.sessions != nil && task != nil && task.ParentOrderID != nil {
		s.eraseRefundedSession(*task.ParentOrderID)
	}
	return requestNo, nil
}

// advanceRefundAfterEligibility 普通未冻结任务走既有通用退款迁移；明确失败冻结任务
// 必须持有与当前版本 / 代次 / 冻结原因 / 收款行全部匹配的有效裁决，才能经专用 CAS
// 转入 refund_pending。普通备注、未知结果、待核验、其它冻结或裁决失效一律拒绝。
func (s *RechargeRefundService) advanceRefundAfterEligibility(rs gptcontract.Store, task *gptdomain.Task, receiptID uint, operator string, now time.Time) (bool, error) {
	if strings.TrimSpace(task.FrozenReason) == "" {
		if !gptapplication.RefundEligible(task) {
			return false, nil
		}
		return rs.ClaimRefundTransition(task, task.Status, gptdomain.StatusRefundPending, operator, now)
	}
	decision, err := rs.LatestRefundDecision(task.ID)
	if err != nil {
		return false, err
	}
	if !validDecision(rs, decision, task, receiptID) {
		return false, nil
	}
	return rs.ClaimRefundAfterDecision(task, receiptID, operator, now)
}

// validDecision 核对裁决仍覆盖本次申请：收款行、版本、代次、冻结原因全部一致，且原因
// 仍通过原因 + 同尝试受控证据的资格判定；裁决后若发生冲正 / 新证据冲突 / 版本或代次推进，
// 旧裁决即判失效。
func validDecision(rs gptcontract.Store, decision *gptcontract.RefundDecision, task *gptdomain.Task, receiptID uint) bool {
	if decision == nil {
		return false
	}
	if decision.ReceiptID != receiptID || decision.Version != task.Version || decision.AttemptNo != task.AttemptNo {
		return false
	}
	evidence, err := rs.LatestDefiniteFailureEvidence(task.ID, task.AttemptNo)
	if err != nil {
		return false
	}
	evidenceSnapshot := gptdomain.FailureEvidence{AttemptNo: task.AttemptNo}
	if evidence != nil {
		evidenceSnapshot = *evidence
	}
	if verdict := gptdomain.RefundDecisionEligibility(decision.FrozenReason, task.AttemptNo, evidenceSnapshot); !verdict.Eligible {
		return false
	}
	return decision.FrozenReason == strings.TrimSpace(task.FrozenReason)
}

// eraseRefundedSession 按父单 ID 尽力而为擦除会话，原因记 refunded；未绑定 / 已终态幂等跳过。
func (s *RechargeRefundService) eraseRefundedSession(orderID uint) {
	if orderID == 0 {
		return
	}
	session, err := s.sessions.GetSessionByOrderID(orderID)
	if err != nil {
		logger.Warnw("session_erase_failed",
			"order_id", orderID, "reason", gptdomain.EraseReasonRefunded, "error", err)
		return
	}
	if session == nil {
		return
	}
	ok, err := s.sessions.EraseSessionByOrderID(orderID, gptdomain.EraseReasonRefunded, s.now())
	if err != nil {
		logger.Warnw("session_erase_failed",
			"order_id", orderID, "reason", gptdomain.EraseReasonRefunded, "error", err)
		return
	}
	if !ok {
		return
	}
	logger.Infow("gpt_recharge_session_erased",
		"session_id", session.ID,
		"order_id", orderID,
		"reason", gptdomain.EraseReasonRefunded)
}

// ConfirmRefund 财务凭渠道凭证核实原路退款到账后幂等落账：写退款账本、传播子单状态、
// 任务关闭。渠道已退而本地中断时重复确认只返回原结果，不重复打款。
func (s *RechargeRefundService) ConfirmRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	if receiptID == 0 || adminID == 0 {
		return gptcontract.ErrRefundNotFound
	}
	now := s.now()

	return s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return gptcontract.ErrRefundTxAdapterMissing
		}
		rs := rechargePort.Recharge()

		receipt, err := rs.GetReceiptByIDForUpdate(receiptID)
		if err != nil {
			return err
		}
		if receipt == nil {
			return gptcontract.ErrRefundNotFound
		}

		// 幂等：已到账收款行复核凭证与经办人一致后直接返回，不重复写账本。
		// 渠道退款号必须与原落账一致：ZPay 未提供退款幂等请求号，不能假定渠道防重，
		// 换号重复确认必须拒绝，否则同一笔实收可能被记成两次退款（缺陷 16/R9）。
		if receipt.Disposition == gptcontract.ReceiptDispositionRefunded {
			// 重复确认只允许原经办人重放：换人重放须重新走核验，不得凭旧凭证落账。
			if proof.OperatorID != adminID {
				return gptcontract.ErrRefundProofInvalid
			}
			if receipt.RefundVerifiedBy != nil && *receipt.RefundVerifiedBy != adminID {
				return gptcontract.ErrRefundProofInvalid
			}
			if err := proof.Validate(receipt); err != nil {
				return err
			}
			persisted := ""
			if receipt.ChannelRefundNo != nil {
				persisted = strings.TrimSpace(*receipt.ChannelRefundNo)
			}
			provided := ""
			if proof.ChannelRefundNo != nil {
				provided = strings.TrimSpace(*proof.ChannelRefundNo)
			}
			if persisted != provided {
				return gptcontract.ErrRefundProofInvalid
			}
			return nil
		}
		if !gptcontract.InFlightRefund(receipt) {
			return gptcontract.ErrRefundNotPending
		}
		if err := proof.Validate(receipt); err != nil {
			return err
		}
		if proof.OperatorID != adminID {
			return gptcontract.ErrRefundProofInvalid
		}

		principal, gross, feeRefunded, feeRefundAmount, err := s.refundAmountsFor(s.paymentReader(tx), receipt)
		if err != nil {
			return err
		}

		var order *orderdomain.Order
		var task *gptdomain.Task
		if receipt.Disposition == gptdomain.ReceiptDispositionAttributed {
			order, err = tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
			if err != nil {
				return err
			}
			if order == nil || order.BizType != constants.FulfillmentTypeGPTRecharge {
				return gptcontract.ErrRefundNotEligible
			}
			task, err = rs.GetTaskByParentOrderID(order.ID)
			if err != nil {
				return err
			}
			// 正常实收找不到任务属数据不一致：拒绝落账，不静默写账本、不置订单 refunded。
			if task == nil {
				return gptcontract.ErrRefundNotEligible
			}
			if err := s.writeRechargeRefundRecord(tx.Orders(), order, principal, gross, feeRefunded, feeRefundAmount, now); err != nil {
				return err
			}
			closed, err := rs.ClaimRefundTransition(task, task.Status, gptdomain.StatusClosed, strconv.FormatUint(uint64(adminID), 10), now)
			if err != nil {
				return err
			}
			if !closed {
				return gptcontract.ErrRefundNotEligible
			}
			// 设计 §4：退款完成且确认未耗卡才允许回池。不释放会在库存里永久滞留
			// reserved 卡（可售数量虚减），故在同一事务内按 CAS 释放；缺证 / 风险卡
			// 保持预占并隔离，登记受控原因供对账 / 人工跟进。
			if err := s.releaseUnusedHoldAfterRefund(tx, rs, task, now); err != nil {
				return err
			}
		}
		// 异常款：不写订单账本、不动任务与卡，仅登记收款行退款事实。
		if err := rs.ConfirmReceiptRefund(receipt, proof, now); err != nil {
			return err
		}
		logger.Infow("gpt_recharge_refund_confirmed",
			"order_no", orderNoOrFallback(order),
			"task_id", taskIDOrZero(task),
			"receipt_id", receipt.ID,
			"trade_no", receipt.ChannelTradeNo,
		)
		return nil
	})
}

// releaseUnusedHoldAfterRefund 退款确认后释放该子单未耗的预留内部卡。
//
// 放卡按三情形显式判定（B01）：
//
//	(a) 从未外发且记录完整：无上游单号、无外发意图（幂等键 / 代次外发证据为空）、
//	    无失败证据、记录自洽（单商品 / 单卡 / SKU 一致）→ 可回池；
//	(b) 有独立未耗证明：当前代次的受控失败证据证明上游未受理（4xx + 明确拒绝码），
//	    且本单没有任何代次留下过受理引用 → 可回池；
//	(c) 未知或风险：其余一切（已外发但无证、证据属于其它代次、其它代次受理过、
//	    记录不自洽、既有隔离卡）→ 不释放，保持预占并隔离，登记受控原因 token 供
//	    对账 / 人工跟进。
//
// 已核销（used）、已被其他路径释放的卡不在此列；形态异常不阻断账本落账（渠道退款已
// 发生，账本必须写下），但留告警与风险事件跟进。
func (s *RechargeRefundService) releaseUnusedHoldAfterRefund(tx ordercontract.Transaction, rs gptcontract.Store, task *gptdomain.Task, now time.Time) error {
	if task == nil || task.ChildOrderID == 0 {
		return nil
	}
	childID := task.ChildOrderID
	secretsPort, ok := any(tx).(rechargeSecretsTx)
	if !ok {
		logger.Warnw("gpt_recharge_refund_release_port_missing", "task_id", task.ID, "child_order_id", childID)
		return nil
	}
	fulfillmentsPort, ok := any(tx).(refundFulfillmentsTx)
	if !ok {
		logger.Warnw("gpt_recharge_refund_fulfillment_port_missing", "task_id", task.ID, "child_order_id", childID)
		return nil
	}
	delivered, err := fulfillmentsPort.Fulfillments().GetByOrderID(childID)
	if err != nil {
		return err
	}
	if delivered != nil {
		logger.Warnw("gpt_recharge_refund_release_skipped_delivered",
			"task_id", task.ID, "child_order_id", childID, "fulfillment_id", delivered.ID)
		return nil
	}
	items, err := tx.Orders().ListItemsByOrderID(childID)
	if err != nil {
		return err
	}
	rechargeSecrets := secretsPort.RechargeSecrets()
	// 完整预留关系（含隔离卡）：把"有占卡但被隔离"当成无占卡会让隔离卡永久挂在
	// 子单上，也会把"隔离 + 正常"两张误判成唯一一张（缺陷 N14）。释放后隔离标记保留，
	// 隔离卡依旧不可分配，处置依据留在卡上。
	reserved, err := rechargeSecrets.ListReservedByChildOrderID(childID)
	if err != nil {
		return err
	}
	if len(reserved) == 0 {
		// 未占用（如已核销、或此前已释放）：无可回池，退款账本照常落。
		return nil
	}
	card := reserved[0]

	selfConsistent := len(items) == 1 && items[0].SKUID != 0 &&
		len(reserved) == 1 &&
		card.ProductID == items[0].ProductID && card.SKUID == items[0].SKUID
	if !selfConsistent {
		return s.keepHoldAsRisk(rechargeSecrets, rs, task, card, childID, "release_shape_inconsistent", now)
	}
	if card.QuarantinedAt != nil {
		// 既有隔离卡不可回池：保持原预占与隔离标记，留告警跟进；缺证 / 风险卡一律不
		// 释放、不核销、不自动换卡（§8.3）。
		logger.Warnw("gpt_recharge_refund_hold_kept_quarantined",
			"task_id", task.ID, "child_order_id", childID, "card_id", card.ID)
		return nil
	}

	// 收集未耗证明事实：受理引用（各代次上游单号）、当前代次受控失败证据、外发意图。
	outboundEvents, err := rs.ListTaskOutboundEvidence(task.ID)
	if err != nil {
		return err
	}
	hasOutboundReference := false
	for _, ev := range outboundEvents {
		if ev.UpstreamUUID != "" {
			hasOutboundReference = true
			break
		}
	}
	outboundIntent := task.UpstreamUUID != nil ||
		(task.IdempotencyKey != nil && strings.TrimSpace(*task.IdempotencyKey) != "")
	failureEvidence, err := rs.LatestDefiniteFailureEvidence(task.ID, task.AttemptNo)
	if err != nil {
		return err
	}
	otherAttemptFailure, err := rs.HasOtherAttemptFailureEvidence(task.ID, task.AttemptNo)
	if err != nil {
		return err
	}

	caseNeverOutbound := !outboundIntent && failureEvidence == nil && !hasOutboundReference && !otherAttemptFailure
	caseBoundProof := failureEvidence != nil &&
		failureEvidence.AttemptNo == task.AttemptNo &&
		failureEvidence.ProvesUpstreamDidNotAccept() &&
		!hasOutboundReference && !otherAttemptFailure
	if !caseNeverOutbound && !caseBoundProof {
		return s.keepHoldAsRisk(rechargeSecrets, rs, task, card, childID, "release_missing_unconsumed_proof", now)
	}

	if err := rechargeSecrets.FinishRecharge(card.ID, items[0].SKUID, childID, false, now); err != nil {
		if errors.Is(err, cardsecretcontract.ErrRechargeHoldNotFound) {
			logger.Warnw("gpt_recharge_refund_release_lost_race",
				"task_id", task.ID, "child_order_id", childID, "card_id", card.ID)
			return nil
		}
		// 其他错误多半是事务级失败（连接/锁），继续写账本只会得到不完整事务。
		return err
	}
	logger.Infow("gpt_recharge_hold_released_after_refund",
		"task_id", task.ID, "child_order_id", childID, "card_id", card.ID)
	return nil
}

// keepHoldAsRisk 把缺证 / 风险卡保留在预占状态：未隔离则隔离（隔离卡不参与后续 FIFO
// 分配），并落一条受控原因事件供对账 / 人工跟进；不核销、不自动换卡。
func (s *RechargeRefundService) keepHoldAsRisk(secrets cardsecretcontract.RechargeRepository, rs gptcontract.Store, task *gptdomain.Task, card cardsecretdomain.Secret, childID uint, reasonToken string, now time.Time) error {
	if card.QuarantinedAt == nil {
		if err := secrets.QuarantineReserved(card.ID, childID, now); err != nil {
			if errors.Is(err, cardsecretcontract.ErrRechargeHoldNotFound) {
				logger.Warnw("gpt_recharge_refund_risk_hold_lost_race",
					"task_id", task.ID, "child_order_id", childID, "card_id", card.ID)
				return nil
			}
			return err
		}
	}
	if _, err := rs.RecordHoldRisk(task.ID, task.AttemptNo, reasonToken, fmt.Sprintf("card:%d", card.ID), now); err != nil {
		return err
	}
	logger.Warnw("gpt_recharge_refund_hold_kept_risk",
		"task_id", task.ID, "child_order_id", childID, "card_id", card.ID, "reason", reasonToken)
	return nil
}

// RecordReversal 登记渠道外部退款 / 冲正：按渠道退款流水去重，冻结任务并保留已交付事实，
// 已耗卡隔离不回池，不改动历史成功。
func (s *RechargeRefundService) RecordReversal(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	if receiptID == 0 || adminID == 0 {
		return gptcontract.ErrRefundNotFound
	}
	now := s.now()

	return s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return gptcontract.ErrRefundTxAdapterMissing
		}
		rs := rechargePort.Recharge()

		receipt, err := rs.GetReceiptByIDForUpdate(receiptID)
		if err != nil {
			return err
		}
		if receipt == nil {
			return gptcontract.ErrRefundNotFound
		}
		switch receipt.Disposition {
		case gptdomain.ReceiptDispositionAttributed, gptdomain.ReceiptDispositionException:
			// 可冲正源处置：尚未退款 / 冲正的实收行。
		case gptcontract.ReceiptDispositionReversed, gptcontract.ReceiptDispositionPartialReversed:
			// 已登记过冲正：只有渠道冲正号、扣回金额、原交易号与币种全部一致才算同一笔的
			// 重复通知，复核后直接返回——不重复冻结、不改写已登记事实。同号换金额（先登记
			// 20 再报 100）属异事实，必须转人工对账：既不能当成幂等重放静默成功，也不能按
			// 本次金额改写账本（缺陷 N07）。
			if proof.SameReversal(receipt) {
				return nil
			}
			logger.Warnw("gpt_recharge_reversal_conflict",
				"receipt_id", receipt.ID,
				"disposition", receipt.Disposition,
				"recorded_refund_no", strValue(receipt.ChannelRefundNo),
				"recorded_amount", reversalAmountText(receipt),
				"reported_refund_no", strValue(proof.ChannelRefundNo),
				"reported_amount", proof.Amount.Decimal.String(),
			)
			return gptcontract.ErrRefundReversalConflict
		default:
			// 已正常退款 / 已解冻等处置不得再被冲正凭证改写，避免与账本事实冲突。
			return gptcontract.ErrRefundNotEligible
		}
		// 全额冲正与部分冲正共用事实核验，只按金额区分：全额走 reversed 冲正账本，
		// 部分只登记扣回并冻结待核，不把部分扣回记成全退，也不触发任何本地再打款。
		partial := !proof.Amount.Decimal.Equal(receipt.Amount.Decimal)
		if partial {
			if err := proof.ValidatePartialReversal(receipt); err != nil {
				return err
			}
		} else if err := proof.ValidateReversal(receipt); err != nil {
			return err
		}
		if proof.OperatorID != adminID {
			return gptcontract.ErrRefundProofInvalid
		}

		// 锁序与退款主路径（收款行 → 父单 → 任务）保持一致：先锁父单再冻结任务。
		// 反序（任务 → 父单）会与 BeginRefund / ConfirmRefund 构成循环等待。
		order, err := tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		task, err := rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		freezeReason := gptcontract.FreezeReasonChannelReversal
		if partial {
			freezeReason = gptcontract.FreezeReasonPartialReversal
		}
		// 异常款（重复 / 少付 / 冲突）与正常任务无关：冲正它不许冻结、迁移或改写正常
		// 任务与预留卡，否则同单 A 正常、B 重复时，处理 B 会把 A 的履约卡死。
		if task != nil && receipt.Disposition != gptdomain.ReceiptDispositionAttributed {
			logger.Warnw("gpt_recharge_reversal_exception_skips_task",
				"task_id", task.ID, "receipt_id", receipt.ID, "disposition", receipt.Disposition)
			task = nil
		}
		if task != nil {
			frozen, err := rs.FreezeTask(task, freezeReason, proof.EvidenceRef, now)
			if err != nil {
				return err
			}
			if !frozen {
				return gptcontract.ErrRefundNotEligible
			}
		}
		var channelRefundNo *string
		if proof.ChannelRefundNo != nil {
			refundNo := strings.TrimSpace(*proof.ChannelRefundNo)
			channelRefundNo = &refundNo
		}
		if partial {
			if err := rs.MarkReceiptPartiallyReversed(receipt, proof.Amount,
				strValue(channelRefundNo), proof.EvidenceRef, proof.OperatorID, now); err != nil {
				return err
			}
			logger.Warnw("gpt_recharge_partial_reversal_recorded",
				"order_no", orderNoOrFallback(order),
				"task_id", taskIDOrZero(task),
				"receipt_id", receipt.ID,
				"trade_no", receipt.ChannelTradeNo,
				"clawback", proof.Amount.Decimal.String(),
			)
			return nil
		}
		if err := rs.MarkReceiptReversed(receipt, proof.Amount,
			strValue(channelRefundNo), proof.EvidenceRef, proof.OperatorID, now); err != nil {
			return err
		}
		logger.Warnw("gpt_recharge_reversal_recorded",
			"order_no", orderNoOrFallback(order),
			"task_id", taskIDOrZero(task),
			"receipt_id", receipt.ID,
			"trade_no", receipt.ChannelTradeNo,
		)
		return nil
	})
}

// ResolveUnpaidRefund 未决退款核实渠道已终止且确证未退后解冻：无外发历史回 awaiting_auth，
// 有外发历史回 manual_review；不恢复旧授权或 queued 代次。
func (s *RechargeRefundService) ResolveUnpaidRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	if receiptID == 0 || adminID == 0 {
		return gptcontract.ErrRefundNotFound
	}
	now := s.now()

	return s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return gptcontract.ErrRefundTxAdapterMissing
		}
		rs := rechargePort.Recharge()

		receipt, err := rs.GetReceiptByIDForUpdate(receiptID)
		if err != nil {
			return err
		}
		if receipt == nil {
			return gptcontract.ErrRefundNotFound
		}
		if !gptcontract.InFlightRefund(receipt) {
			return gptcontract.ErrRefundNotPending
		}
		if err := proof.ValidateUnpaidResolution(receipt); err != nil {
			return err
		}
		if proof.OperatorID != adminID {
			return gptcontract.ErrRefundProofInvalid
		}

		// 与退款主路径同序：收款行 → 父单 → 任务。父单锁先取，避免与
		// BeginRefund/ConfirmRefund 形成"任务 ↔ 父单"循环等待。
		order, err := tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		task, err := rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		// 只有已归属的正常实收才对应任务状态机；异常款（重复 / 少付 / 冲突）与正常任务
		// 无关，解冻它不许迁移、冻结或改写正常任务与预留卡。
		if receipt.Disposition == gptdomain.ReceiptDispositionAttributed {
			if task == nil {
				return gptcontract.ErrRefundNotEligible
			}
			// 是否"在途"只能看外发证据，不能只看代次（缺陷 N06）：代次非零也可能只是
			// 撤销排队后推进过（从未外发），按代次判定会把它冻进人工、让买家卡在那儿等。
			outbound := task.UpstreamUUID != nil || task.IdempotencyKey != nil
			if !outbound {
				// 从未外发：退回全新授权，由买家重新预览确认。
				advanced, err := rs.ClaimRefundTransition(task, task.Status, gptdomain.StatusAwaitingAuth, strconv.FormatUint(uint64(adminID), 10), now)
				if err != nil {
					return err
				}
				if !advanced {
					return gptcontract.ErrRefundNotEligible
				}
			} else {
				// 已外发：退回人工复核并按审计恢复失败类别、推进版本。旧裁决绑定的版本已
				// 失效，再次认领必须重新裁决；未恢复出失败类别时保持人工阻断。
				decision, err := rs.LatestRefundDecision(task.ID)
				if err != nil {
					return err
				}
				restoredReason := ""
				if decision != nil {
					restoredReason = strings.TrimSpace(decision.FrozenReason)
				}
				if restoredReason == "" {
					restoredReason = gptapplication.UnknownOutcomeReason
				}
				advanced, err := rs.RestoreManualReviewAfterUnpaid(task, restoredReason, strconv.FormatUint(uint64(adminID), 10), now)
				if err != nil {
					return err
				}
				if !advanced {
					return gptcontract.ErrRefundNotEligible
				}
			}
		}
		if err := rs.ResolveUnpaidReceiptRefund(receipt, proof, now); err != nil {
			return err
		}
		logger.Infow("gpt_recharge_refund_resolved",
			"order_no", orderNoOrFallback(order),
			"task_id", taskIDOrZero(task),
			"receipt_id", receipt.ID,
			"trade_no", receipt.ChannelTradeNo,
		)
		return nil
	})
}

// rejectRechargeOrder 充值专用订单禁止走通用手工退款 / 退钱包 / 事后改手续费绕行，
// 只能经充值专用原路退款链路处理。
func rejectRechargeOrder(order *orderdomain.Order) bool {
	return order != nil && order.BizType == constants.FulfillmentTypeGPTRecharge
}

// writeRechargeRefundRecord 仅在父单写一次本金 / 买家实付退款记录并传播子单状态；
// 不走钱包入账，不触发分销 / 等级回冲。
func (s *RechargeRefundService) writeRechargeRefundRecord(
	orders ordercontract.Store,
	order *orderdomain.Order,
	principal money.Amount,
	gross money.Amount,
	feeRefunded bool,
	feeRefundAmount money.Amount,
	now time.Time,
) error {
	currency := strings.ToUpper(strings.TrimSpace(order.Currency))
	if currency == "" {
		currency = "CNY"
	}
	record := &orderdomain.OrderRefundRecord{
		UserID:                   order.UserID,
		GuestEmail:               order.GuestEmail,
		OrderID:                  order.ID,
		Type:                     constants.OrderRefundTypeRecharge,
		Amount:                   money.FromDecimal(principal.Round(2)),
		PaymentFeeRefunded:       feeRefunded,
		PaymentFeeRefundedAmount: feeRefundAmount,
		Currency:                 currency,
		Remark:                   "gpt recharge original-channel refund",
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := orders.CreateRefundRecord(record); err != nil {
		return ErrRefundRecordCreateFailed
	}

	newRefunded := order.RefundedAmount.Decimal.Add(gross.Decimal).Round(2)
	updates := map[string]interface{}{
		"refunded_amount": money.FromDecimal(newRefunded),
		"status":          constants.OrderStatusRefunded,
		"updated_at":      now,
	}
	if err := orders.UpdateFields(order.ID, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	return applyParentRefundChildStatusUpdates(orders, order.ID, constants.OrderStatusRefunded, now)
}

// boundPayment 只读收款行绑定的该笔 payment_id 快照；不调用整单汇总手续费快照。
// 同时核对支付单归属与收款行订单一致，防止串单退款。
func (s *RechargeRefundService) boundPayment(payments rechargePaymentReader, receipt *gptdomain.Receipt) (*paymentdomain.Payment, error) {
	if payments == nil || receipt.PaymentID == nil {
		return nil, gptcontract.ErrRefundNotEligible
	}
	payment, err := payments.GetByID(*receipt.PaymentID)
	if err != nil {
		return nil, err
	}
	if payment == nil || payment.Status != constants.PaymentStatusSuccess {
		return nil, gptcontract.ErrRefundNotEligible
	}
	if err := verifyReceiptPaymentIdentity(receipt, payment); err != nil {
		return nil, err
	}
	return payment, nil
}

// refundAmountsFor 计算本收款行的退款金额（认领与落账共用同一口径）：
//   - 已归属正常实收：沿用支付单的应付 / 手续费快照，本金 + 渠道手续费退款；但合计与
//     本金都以该收款行自身实收为上限，绝不退超过真实到账的钱。
//   - 异常实收（重复 / 少付 / 冲突）：退款对象就是这笔异常到账，按收款行实收全额退，
//     不带手续费快照（手续费属于原正常款那一笔）。
func (s *RechargeRefundService) refundAmountsFor(payments rechargePaymentReader, receipt *gptdomain.Receipt) (money.Amount, money.Amount, bool, money.Amount, error) {
	zero := money.FromDecimal(decimal.Zero)
	if receipt == nil {
		return zero, zero, false, zero, gptcontract.ErrRefundNotEligible
	}
	if receipt.Disposition == gptdomain.ReceiptDispositionException {
		if err := s.boundPaymentIdentity(payments, receipt); err != nil {
			return zero, zero, false, zero, err
		}
		return receipt.Amount, receipt.Amount, false, zero, nil
	}
	payment, err := s.boundPayment(payments, receipt)
	if err != nil {
		return zero, zero, false, zero, err
	}
	principal, feeRefunded, feeRefundAmount, gross := gptapplication.RefundSnapshot(
		payment.Amount.Decimal, payment.FeeAmount.Decimal, payment.FeePolicy)
	if gross.Decimal.GreaterThan(receipt.Amount.Decimal) ||
		principal.Decimal.GreaterThan(receipt.Amount.Decimal) {
		principal = receipt.Amount
		gross = receipt.Amount
		feeRefunded = false
		feeRefundAmount = zero
	}
	return principal, gross, feeRefunded, feeRefundAmount, nil
}

// boundPaymentIdentity 核支付单存在且与收款行是同一笔钱（同父单 + 原商户 + 支付尝试），
// 但不要求支付状态已成功：异常实收的"钱确实到账"由收款行本身证明，用支付状态把它们挡在
// 退款之外会让异常款永远退不掉；身份核对则必须做，否则会退到别的渠道 / 别的尝试上。
func (s *RechargeRefundService) boundPaymentIdentity(payments rechargePaymentReader, receipt *gptdomain.Receipt) error {
	if payments == nil || receipt == nil || receipt.PaymentID == nil {
		return gptcontract.ErrRefundNotEligible
	}
	payment, err := payments.GetByID(*receipt.PaymentID)
	if err != nil {
		return err
	}
	if payment == nil {
		return gptcontract.ErrRefundNotEligible
	}
	return verifyReceiptPaymentIdentity(receipt, payment)
}

// receiptGrossOfOrder 汇总父单全部收款行（正常 + 异常）的实收合计，作为"整单总退款
// 不超过整单实收"的总量上限；不使用订单应付快照，避免把重复实收当成同一笔钱。
func (s *RechargeRefundService) receiptGrossOfOrder(rs gptcontract.Store, orderID uint) (decimal.Decimal, error) {
	if orderID == 0 {
		return decimal.Zero, nil
	}
	receipts, err := rs.ListReceiptsByOrderID(orderID)
	if err != nil {
		return decimal.Zero, err
	}
	sum := decimal.Zero
	for _, r := range receipts {
		if r == nil {
			continue
		}
		sum = sum.Add(r.Amount.Decimal)
	}
	return sum, nil
}

// refundedGross 汇总父单已落账的充值退款总额（本金 + 渠道手续费退款额）；非充值类型记录不计入。
func (s *RechargeRefundService) refundedGross(orders ordercontract.Store, orderID uint) (decimal.Decimal, error) {
	if orderID == 0 {
		return decimal.Zero, nil
	}
	records, err := orders.ListRefundRecordsByOrderIDs([]uint{orderID})
	if err != nil {
		return decimal.Zero, err
	}
	sum := decimal.Zero
	for i := range records {
		rec := &records[i]
		if rec.Type != constants.OrderRefundTypeRecharge {
			continue
		}
		sum = sum.Add(rec.Amount.Decimal).Add(rec.PaymentFeeRefundedAmount.Decimal)
	}
	return sum, nil
}

// settledRefundDispositions 已落账 / 已冲正 / 已解冻的收款行处置：不再计入在途汇总，
// 避免已退款金额同时进入账本与在途口径，保守多算误挡第二笔合法退款。
var settledRefundDispositions = map[string]bool{
	gptcontract.ReceiptDispositionRefunded:        true,
	gptcontract.ReceiptDispositionReversed:        true,
	gptcontract.ReceiptDispositionRefundCancelled: true,
	// 部分冲正已冻结待核、本身不可再认领退款：既不是在途，也不得继续按全额在途口径
	// 占用同父单的退款额度（否则会误挡其他合法退款）。
	gptcontract.ReceiptDispositionPartialReversed: true,
}

// inFlightRefundGross 汇总同父单其他在途退款收款行的实收；排除当前收款行自身，
// 也排除已落账（refunded）/已冲正（reversed）/已解冻（refund_cancelled）/已部分冲正
// （partial_reversed）的行。
func (s *RechargeRefundService) inFlightRefundGross(rs gptcontract.Store, orderID uint, currentReceiptID uint) (decimal.Decimal, error) {
	if orderID == 0 {
		return decimal.Zero, nil
	}
	receipts, err := rs.ListReceiptsByOrderID(orderID)
	if err != nil {
		return decimal.Zero, err
	}
	sum := decimal.Zero
	for _, r := range receipts {
		if r == nil || r.ID == currentReceiptID || r.RefundRequestNo == nil {
			continue
		}
		if settledRefundDispositions[r.Disposition] {
			continue
		}
		sum = sum.Add(r.Amount.Decimal)
	}
	return sum, nil
}

// assertClaimable 复核收款行尚未退款 / 冲正，也不在另一笔在途退款中。
// paymentReader 取事务内的支付只读端口。
//
// 全局仓储（s.payments）走的是连接池里的另一条连接：事务已持连接时，单连接池
// （SQLite MaxOpenConns=1）下这一步会互相等死（缺陷 N15 / R03）。装配层必须通过
// order store 的 WithPaymentTxStore 注入事务内工厂；未注入时这里回落全局仓储并只
// 告警一次，让缺口可见而不是静默自锁。
func (s *RechargeRefundService) paymentReader(tx ordercontract.Transaction) rechargePaymentReader {
	if port, ok := any(tx).(refundPaymentsTx); ok {
		if reader := port.Payments(); reader != nil {
			return reader
		}
	}
	s.fallbackWarn.Do(func() {
		logger.Warnw("gpt_recharge_refund_payment_tx_reader_missing",
			"hint", "order store 未注入 WithPaymentTxStore；单连接池下退款事务会自锁")
	})
	return s.payments
}

func (s *RechargeRefundService) assertClaimable(receipt *gptdomain.Receipt) error {
	switch receipt.Disposition {
	case gptdomain.ReceiptDispositionAttributed, gptdomain.ReceiptDispositionException:
		if receipt.RefundRequestNo != nil {
			return gptcontract.ErrRefundAlreadyPending
		}
		return nil
	case gptcontract.ReceiptDispositionRefunded, gptcontract.ReceiptDispositionReversed,
		gptcontract.ReceiptDispositionRefundCancelled:
		return gptcontract.ErrRefundNotEligible
	default:
		return gptcontract.ErrRefundNotEligible
	}
}

// refundConfig 读退款时间窗配置；读取失败按默认值处理（保守：默认窗口）。
func (s *RechargeRefundService) refundConfig() settingscontract.OrderRefundConfig {
	cfg := settingsapp.DefaultOrderRefundConfig()
	if s.settings != nil {
		if loaded, err := s.settings.GetOrderRefundConfig(); err == nil {
			cfg = loaded
		}
	}
	return cfg
}

// windowExpired 纯函数判定，配置由调用方在事务外取好传入。
func windowExpired(order *orderdomain.Order, cfg settingscontract.OrderRefundConfig, now time.Time) bool {
	return settingsapp.IsOrderRefundWindowExpired(order.CreatedAt, order.PaidAt, cfg.MaxRefundDays, now)
}

func newRechargeRefundRequestNo(receiptID uint) (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return fmt.Sprintf("RGP-RFD-%06d-%s", receiptID, hex.EncodeToString(raw)), nil
}

func safeUint(p *uint) uint {
	if p == nil {
		return 0
	}
	return *p
}

// orderNoOrFallback 日志只记订单号；订单未加载（异常款路径）时回落空串，不记联系方式。
func orderNoOrFallback(order *orderdomain.Order) string {
	if order == nil {
		return ""
	}
	return order.OrderNo
}

func taskIDOrZero(task *gptdomain.Task) uint {
	if task == nil {
		return 0
	}
	return task.ID
}

func strValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// reversalAmountText 已登记扣回金额的日志文本；历史冲正（本次上线前登记、没有独立
// 金额列）返回空串，表示无法核对，必须人工对账。
func reversalAmountText(receipt *gptdomain.Receipt) string {
	if receipt == nil || receipt.ReversalAmount == nil {
		return ""
	}
	return receipt.ReversalAmount.Decimal.String()
}

// utcNow 每次调用都重新取当前 UTC 时间。`time.Now().UTC` 是**方法值**，绑定在求值时
// 的那一刻：把它当默认时钟注入，会让长时间运行的进程一直用"构造瞬间"的时间。
func utcNow() time.Time { return time.Now().UTC() }

// verifyReceiptPaymentIdentity 核对支付单与收款行快照是同一笔钱：同单之外还要核原商户
// （渠道 provider）与支付尝试（本地网关单号 / 尝试键）。只看"同父单"会让另一渠道、
// 另一次尝试的支付单冒充本收款行的退款对象（缺陷 N15）。
func verifyReceiptPaymentIdentity(receipt *gptdomain.Receipt, payment *paymentdomain.Payment) error {
	if receipt == nil || payment == nil {
		return gptcontract.ErrRefundNotEligible
	}
	orderID := safeUint(receipt.OrderID)
	if orderID == 0 {
		orderID = safeUint(receipt.FulfillmentOrderID)
	}
	if orderID == 0 || payment.OrderID != orderID {
		return gptcontract.ErrRefundProofInvalid
	}
	provider := strings.TrimSpace(receipt.Provider)
	if provider == "" || !strings.EqualFold(strings.TrimSpace(payment.ProviderType), provider) {
		// 原商户不明确或与支付单渠道不符：不知道该退给哪个渠道，拒绝落账。
		return gptcontract.ErrRefundProofInvalid
	}
	attempt := strings.TrimSpace(receipt.GatewayOrderNo)
	if attempt == "" || strings.TrimSpace(payment.GatewayOrderNo) != attempt {
		return gptcontract.ErrRefundProofInvalid
	}
	if payment.PaymentAttemptKey == nil || strings.TrimSpace(*payment.PaymentAttemptKey) != attempt {
		return gptcontract.ErrRefundProofInvalid
	}
	return nil
}
