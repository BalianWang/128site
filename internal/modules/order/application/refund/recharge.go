package refund

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

// rechargePaymentReader 只读收款行绑定的该笔支付快照；禁止汇总整单其他支付。
type rechargePaymentReader interface {
	GetByID(id uint) (*paymentdomain.Payment, error)
}

// RechargeRefundOptions 充值专用原路退款编排服务的构造参数。
type RechargeRefundOptions struct {
	OrderStore ordercontract.Store
	Payments   rechargePaymentReader
	Settings   *settingsapp.Service
	Now        func() time.Time
}

// RechargeRefundService 编排充值订单的财务审核、原路退款、外部冲正登记与未决退款解冻。
// 首发仅全额退款；不调用自动打款，渠道办理由财务在易支付后台完成后凭凭证落账。
type RechargeRefundService struct {
	orderStore ordercontract.Store
	payments   rechargePaymentReader
	settings   *settingsapp.Service
	now        func() time.Time
}

// NewRechargeRefundService 构造充值退款编排服务。
func NewRechargeRefundService(opts RechargeRefundOptions) *RechargeRefundService {
	now := opts.Now
	if now == nil {
		now = time.Now().UTC
	}
	return &RechargeRefundService{
		orderStore: opts.OrderStore,
		payments:   opts.Payments,
		settings:   opts.Settings,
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
	var requestNo string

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

		payment, err := s.boundPayment(receipt)
		if err != nil {
			return err
		}
		_, _, _, gross := gptapplication.RefundSnapshot(
			payment.Amount.Decimal, payment.FeeAmount.Decimal, payment.FeePolicy)

		// 累计口径：该收款行对应父单已退 + 其他在途退款 + 本次申请 ≤ 实收。
		// 取数来源（不新增迁移）：已退 = 父单退款账本记录（本金 + 渠道手续费退款额）；
		// 在途 = 同父单其他 RefundRequestNo 未释放的收款行实收；本次 = 当前快照 gross。
		refundedGross, err := s.refundedGross(tx.Orders(), safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		inFlightGross, err := s.inFlightRefundGross(rs, safeUint(receipt.OrderID), receipt.ID)
		if err != nil {
			return err
		}
		if refundedGross.Add(inFlightGross).Add(gross.Decimal).GreaterThan(receipt.Amount.Decimal) {
			return gptcontract.ErrRefundNotEligible
		}

		operator := strconv.FormatUint(uint64(adminID), 10)
		requestNo, err = newRechargeRefundRequestNo(receipt.ID)
		if err != nil {
			return err
		}
		claimed, err := rs.ClaimReceiptRefund(receipt, requestNo, operator, now)
		if err != nil {
			return err
		}
		if !claimed {
			return gptcontract.ErrRefundAlreadyPending
		}

		var task *gptdomain.Task
		var order *orderdomain.Order
		// 异常款不冲订单、不动任务；仅已归属正常实收进入退款审核链路。
		if receipt.Disposition == gptdomain.ReceiptDispositionAttributed {
			task, err = rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
			if err != nil {
				return err
			}
			if task == nil || !gptapplication.RefundEligible(task) {
				return gptcontract.ErrRefundNotEligible
			}
			order, err = tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
			if err != nil {
				return err
			}
			if order == nil || order.BizType != constants.FulfillmentTypeGPTRecharge || order.PaidAt == nil {
				return gptcontract.ErrRefundNotEligible
			}
			if s.windowExpired(order, now) {
				return ErrOrderRefundExpired
			}
			advanced, err := rs.ClaimRefundTransition(task, task.Status, gptdomain.StatusRefundPending, operator, now)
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
	return requestNo, nil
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
		if receipt.Disposition == gptcontract.ReceiptDispositionRefunded {
			if proof.OperatorID != adminID {
				return gptcontract.ErrRefundProofInvalid
			}
			return proof.Validate(receipt)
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

		payment, err := s.boundPayment(receipt)
		if err != nil {
			return err
		}
		principal, feeRefunded, feeRefundAmount, gross := gptapplication.RefundSnapshot(
			payment.Amount.Decimal, payment.FeeAmount.Decimal, payment.FeePolicy)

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
		}
		// 异常款：不写订单账本、不动任务与卡，仅登记收款行退款事实。
		if err := rs.ConfirmReceiptRefund(receipt, proof.ChannelRefundNo, now); err != nil {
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
		case gptcontract.ReceiptDispositionReversed:
			// 按渠道退款流水去重：同一冲正重复通知只复核，不重复冻结。
			if proof.ChannelRefundNo != nil && receipt.ChannelRefundNo != nil &&
				*proof.ChannelRefundNo == *receipt.ChannelRefundNo {
				return nil
			}
			return gptcontract.ErrRefundNotEligible
		default:
			// 已正常退款 / 已解冻等处置不得再被冲正凭证改写，避免与账本事实冲突。
			return gptcontract.ErrRefundNotEligible
		}
		if err := proof.ValidateReversal(receipt); err != nil {
			return err
		}
		if proof.OperatorID != adminID {
			return gptcontract.ErrRefundProofInvalid
		}

		task, err := rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		if task != nil {
			frozen, err := rs.FreezeReversal(task, "channel_reversal", proof.EvidenceRef, now)
			if err != nil {
				return err
			}
			if !frozen {
				return gptcontract.ErrRefundNotEligible
			}
		}
		order, err := tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		var channelRefundNo *string
		if proof.ChannelRefundNo != nil {
			refundNo := strings.TrimSpace(*proof.ChannelRefundNo)
			channelRefundNo = &refundNo
		}
		if err := rs.MarkReceiptReversed(receipt, strValue(channelRefundNo), proof.EvidenceRef, now); err != nil {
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

		task, err := rs.GetTaskByParentOrderID(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		if task == nil {
			return gptcontract.ErrRefundNotEligible
		}
		restoreTo := gptdomain.StatusAwaitingAuth
		if task.UpstreamUUID != nil || task.AttemptNo != 0 {
			restoreTo = gptdomain.StatusManualReview
		}
		advanced, err := rs.ClaimRefundTransition(task, task.Status, restoreTo, strconv.FormatUint(uint64(adminID), 10), now)
		if err != nil {
			return err
		}
		if !advanced {
			return gptcontract.ErrRefundNotEligible
		}
		if err := rs.ResolveUnpaidReceiptRefund(receipt, restoreTo, now); err != nil {
			return err
		}
		order, err := tx.Orders().GetByIDForUpdate(safeUint(receipt.OrderID))
		if err != nil {
			return err
		}
		logger.Infow("gpt_recharge_refund_resolved",
			"order_no", orderNoOrFallback(order),
			"task_id", task.ID,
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
func (s *RechargeRefundService) boundPayment(receipt *gptdomain.Receipt) (*paymentdomain.Payment, error) {
	if s.payments == nil || receipt.PaymentID == nil {
		return nil, gptcontract.ErrRefundNotEligible
	}
	payment, err := s.payments.GetByID(*receipt.PaymentID)
	if err != nil {
		return nil, err
	}
	if payment == nil || payment.Status != constants.PaymentStatusSuccess {
		return nil, gptcontract.ErrRefundNotEligible
	}
	orderID := safeUint(receipt.OrderID)
	if orderID == 0 {
		orderID = safeUint(receipt.FulfillmentOrderID)
	}
	if orderID == 0 || payment.OrderID != orderID {
		return nil, gptcontract.ErrRefundProofInvalid
	}
	return payment, nil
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
}

// inFlightRefundGross 汇总同父单其他在途退款收款行的实收；排除当前收款行自身，
// 也排除已落账（refunded）/已冲正（reversed）/已解冻（refund_cancelled）的行。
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

func (s *RechargeRefundService) windowExpired(order *orderdomain.Order, now time.Time) bool {
	cfg := settingsapp.DefaultOrderRefundConfig()
	if s.settings != nil {
		loaded, err := s.settings.GetOrderRefundConfig()
		if err == nil {
			cfg = loaded
		}
	}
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
