package gptrecharge

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

var (
	ErrRechargeAttemptNotFound  = errors.New("gpt recharge attempt not found")
	ErrRechargeAttemptAmbiguous = errors.New("gpt recharge attempt ambiguous")
	ErrRechargeReceiptInvalid   = errors.New("gpt recharge receipt evidence invalid")
	ErrRechargeAmountMismatch   = errors.New("gpt recharge amount mismatch")
	ErrRechargeCurrencyMismatch = errors.New("gpt recharge currency mismatch")
	ErrRechargeChannelMismatch  = errors.New("gpt recharge channel mismatch")
	ErrRechargeLookupMissing    = errors.New("gpt recharge lookup capability missing")
	ErrRechargeUpdateFailed     = errors.New("gpt recharge persistence failed")
)

// ApplyRechargeReceipt 在同一事务内完成证据复核、实收归属或可信异常登记。
// 回调（验签）与查单（key 鉴权）两条证据路径共用本方法与同一记账事务。
func (s *Service) ApplyRechargeReceipt(ctx context.Context, evidence paymentcontract.EpayEvidence) error {
	if !s.cfg.Enabled {
		return ErrRechargeDisabled
	}
	if err := validateRechargeReceiptEvidence(evidence); err != nil {
		return err
	}

	lookup, ok := any(s.paymentStore).(paymentcontract.RechargePaymentLookup)
	if !ok {
		// 缺能力拒绝并告警，绝不回退通用 GetByGatewayOrderNo 或按最新记录认领。
		return ErrRechargeLookupMissing
	}
	attempt, err := lookup.FindRechargeAttempt(evidence.GatewayOrderNo)
	if err != nil {
		if errors.Is(err, paymentcontract.ErrRechargeAttemptAmbiguous) {
			return ErrRechargeAttemptAmbiguous
		}
		return ErrRechargeUpdateFailed
	}
	if attempt == nil {
		return ErrRechargeAttemptNotFound
	}

	return s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		return s.applyReceiptInTx(tx, rechargePort.Recharge(), attempt, evidence)
	})
}

// RecheckRechargePayment 按既有支付尝试的持久化网关单号主动查单并复用实收事务。
// 查单结果不明时返回错误，调用方不得据此确认收款；查单命中后与回调走同一归属规则。
func (s *Service) RecheckRechargePayment(ctx context.Context, paymentID uint) error {
	if !s.cfg.Enabled {
		return ErrRechargeDisabled
	}
	if s.verifier == nil {
		return ErrRechargeChannel
	}
	attempt, err := s.paymentStore.GetByID(paymentID)
	if err != nil || attempt == nil {
		return ErrRechargeInvalid
	}
	if attempt.PaymentAttemptKey == nil || *attempt.PaymentAttemptKey != attempt.GatewayOrderNo {
		return ErrRechargeInvalid
	}
	if snapshotString(attempt, "biz_type") != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeInvalid
	}
	if strings.TrimSpace(attempt.GatewayOrderNo) == "" {
		return ErrRechargeInvalid
	}

	raw := jsonmap.JSON{
		"merchant_id":  snapshotString(attempt, "merchant_id"),
		"epay_version": snapshotString(attempt, "epay_version"),
		"gateway_url":  s.cfg.MerchantBaseURL,
	}
	evidence, err := s.verifier.QueryRecharge(ctx, raw, attempt.GatewayOrderNo)
	if err != nil {
		return err
	}
	return s.ApplyRechargeReceipt(ctx, evidence)
}

func validateRechargeReceiptEvidence(evidence paymentcontract.EpayEvidence) error {
	if strings.TrimSpace(evidence.MerchantID) == "" ||
		strings.TrimSpace(evidence.GatewayOrderNo) == "" ||
		strings.TrimSpace(evidence.TradeNo) == "" ||
		strings.TrimSpace(evidence.PaymentType) == "" ||
		strings.TrimSpace(evidence.AmountRaw) == "" ||
		strings.TrimSpace(evidence.Currency) == "" ||
		strings.TrimSpace(evidence.Source) == "" ||
		strings.TrimSpace(evidence.ProofKind) == "" ||
		strings.TrimSpace(evidence.Status) == "" {
		return ErrRechargeReceiptInvalid
	}
	switch evidence.ProofKind {
	case paymentcontract.EpayProofCallbackMD5Signed, paymentcontract.EpayProofQueryKeyAuthenticated:
	default:
		return ErrRechargeReceiptInvalid
	}
	switch evidence.Status {
	case constants.EpayTradeStatusSuccess, constants.AlipayTradeStatusFinished:
	default:
		return ErrRechargeReceiptInvalid
	}
	if !strings.EqualFold(evidence.PaymentType, constants.PaymentChannelTypeAlipay) {
		return ErrRechargeChannelMismatch
	}
	return nil
}

func (s *Service) applyReceiptInTx(
	tx paymentcontract.Transaction,
	rechargeStore gptcontract.Store,
	attempt *paymentdomain.Payment,
	evidence paymentcontract.EpayEvidence,
) error {
	parent, err := tx.Orders().GetByIDForUpdate(attempt.OrderID)
	if err != nil || parent == nil {
		return ErrRechargeInvalid
	}
	if parent.ParentID != nil || parent.BizType != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeInvalid
	}

	children, err := tx.Orders().ListChildren(parent.ID)
	if err != nil || len(children) != 1 {
		return ErrRechargeInvalid
	}
	lockedChild, err := tx.Orders().GetByIDForUpdate(children[0].ID)
	if err != nil || lockedChild == nil {
		return ErrRechargeInvalid
	}
	if lockedChild.ParentID == nil || *lockedChild.ParentID != parent.ID ||
		lockedChild.BizType != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeInvalid
	}

	items, err := tx.Orders().ListItemsByOrderID(lockedChild.ID)
	if err != nil || len(items) != 1 {
		return ErrRechargeInvalid
	}
	item := items[0]
	if item.FulfillmentType != constants.FulfillmentTypeGPTRecharge || item.Quantity != 1 {
		return ErrRechargeInvalid
	}
	if s.cfg.ProductID != "" && strconv.FormatUint(uint64(item.ProductID), 10) != s.cfg.ProductID {
		return ErrRechargeInvalid
	}

	task, err := rechargeStore.GetTaskByChildOrderID(lockedChild.ID)
	if err != nil || task == nil {
		return ErrRechargeInvalid
	}
	if task.ParentOrderID == nil || *task.ParentOrderID != parent.ID {
		return ErrRechargeInvalid
	}

	lockedPayment, err := tx.Payments().GetByIDForUpdate(attempt.ID)
	if err != nil || lockedPayment == nil {
		return ErrRechargeInvalid
	}
	if lockedPayment.OrderID != parent.ID {
		return ErrRechargeInvalid
	}
	if lockedPayment.ProviderType != constants.PaymentProviderEpay ||
		lockedPayment.ChannelType != constants.PaymentChannelTypeAlipay {
		return ErrRechargeChannelMismatch
	}
	if lockedPayment.PaymentAttemptKey == nil ||
		*lockedPayment.PaymentAttemptKey != lockedPayment.GatewayOrderNo ||
		lockedPayment.GatewayOrderNo != evidence.GatewayOrderNo {
		return ErrRechargeInvalid
	}
	if snapshotString(lockedPayment, "biz_type") != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeInvalid
	}
	if snapshotString(lockedPayment, "merchant_id") != strings.TrimSpace(evidence.MerchantID) {
		return ErrRechargeChannelMismatch
	}

	channel, err := tx.PaymentChannels().GetByID(lockedPayment.ChannelID)
	if err != nil || channel == nil {
		return ErrRechargeChannel
	}
	if channel.ProviderType != constants.PaymentProviderEpay ||
		channel.ChannelType != constants.PaymentChannelTypeAlipay || !channel.IsActive {
		return ErrRechargeChannelMismatch
	}

	amount, err := decimal.NewFromString(strings.TrimSpace(evidence.AmountRaw))
	if err != nil || amount.LessThanOrEqual(decimal.Zero) {
		return ErrRechargeReceiptInvalid
	}
	currency := strings.ToUpper(strings.TrimSpace(evidence.Currency))
	if currency != strings.ToUpper(lockedPayment.Currency) {
		return ErrRechargeCurrencyMismatch
	}

	existing, err := rechargeStore.GetReceiptByTrade(
		constants.PaymentProviderEpay, strings.TrimSpace(evidence.MerchantID), evidence.TradeNo)
	if err != nil {
		return ErrRechargeUpdateFailed
	}

	// 同一交易号已归属另一笔尝试/另一父单：无论本单当前处于什么状态，
	// 冻结差异、不改原归属、不重复落库。
	if existing != nil &&
		(existing.PaymentID == nil || *existing.PaymentID != lockedPayment.ID ||
			existing.OrderID == nil || *existing.OrderID != parent.ID) {
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, existing)
	}

	switch {
	case lockedPayment.Status == constants.PaymentStatusSuccess:
		if existing == nil {
			// 同网关单号第二笔不同交易号，原单已归属：重复款登记异常。
			return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
				evidence, amount, currency, constants.PaymentExceptionRechargeDuplicate, true, nil)
		}
		if !existing.Amount.Decimal.Equal(amount) || !strings.EqualFold(existing.Currency, currency) {
			// 同一笔尝试迟到事实与既有实收不符：冻结差异，不回退、不覆盖。
			return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
				evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, existing)
		}
		// 幂等回放：证据与既有实收一致，不重复落库。
		return nil

	case parent.Status == constants.OrderStatusCanceled || task.Status == gptdomain.StatusClosed:
		// 闭单先赢：迟到实收只登记异常，不重开、不重占卡、不履约。
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionClosedOrderSucceeded, true, existing)

	case lockedPayment.SupersededAt != nil:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionSupersededSucceeded, false, existing)

	case parent.Status == constants.OrderStatusPaid || parent.PaidAt != nil:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeDuplicate, true, existing)

	case parent.Status != constants.OrderStatusPendingPayment || task.Status != gptdomain.StatusPendingPayment:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, existing)

	case !amount.Equal(lockedPayment.Amount.Decimal):
		code := constants.PaymentExceptionRechargeAmountMismatch
		if amount.LessThan(lockedPayment.Amount.Decimal) {
			code = constants.PaymentExceptionUnderpaidSucceeded
		}
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, code, false, existing)

	default:
		return s.recordAttributed(tx, rechargeStore, lockedPayment, parent, lockedChild, task,
			evidence, amount, currency)
	}
}

func (s *Service) recordAttributed(
	tx paymentcontract.Transaction,
	rechargeStore gptcontract.Store,
	lockedPayment *paymentdomain.Payment,
	parent, child *orderdomain.Order,
	task *gptdomain.Task,
	evidence paymentcontract.EpayEvidence,
	amount decimal.Decimal,
	currency string,
) error {
	now := time.Now().UTC()

	claimed, err := rechargeStore.Claim(
		task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusAwaitingAuth, now)
	if err != nil {
		return err
	}
	if !claimed {
		return ErrRechargeAttemptConflict
	}
	if err := rechargeStore.ClearPendingSlot(task.ID, now); err != nil {
		return err
	}

	lockedPayment.Status = constants.PaymentStatusSuccess
	lockedPayment.PaidAt = &now
	lockedPayment.ProviderRef = strings.TrimSpace(evidence.TradeNo)
	lockedPayment.ExceptionCode = ""
	lockedPayment.UpdatedAt = now
	lockedPayment.ProviderPayload = mergeEvidenceSnapshot(lockedPayment.ProviderPayload, evidence)
	if err := tx.Payments().Update(lockedPayment); err != nil {
		return err
	}

	online := money.FromDecimal(amount)
	orderUpdates := map[string]any{
		"status":             constants.OrderStatusPaid,
		"paid_at":            now,
		"online_paid_amount": online,
		"updated_at":         now,
	}
	if err := tx.Orders().UpdateStatus(parent.ID, constants.OrderStatusPaid, orderUpdates); err != nil {
		return err
	}
	if err := tx.Orders().UpdateStatus(child.ID, constants.OrderStatusPaid, orderUpdates); err != nil {
		return err
	}

	receipt := &gptdomain.Receipt{
		Provider:           constants.PaymentProviderEpay,
		MerchantAccount:    strings.TrimSpace(evidence.MerchantID),
		ChannelTradeNo:     strings.TrimSpace(evidence.TradeNo),
		GatewayOrderNo:     evidence.GatewayOrderNo,
		PaymentID:          &lockedPayment.ID,
		OrderID:            &parent.ID,
		FulfillmentOrderID: &parent.ID,
		Amount:             online,
		Currency:           currency,
		EvidenceSource:     evidence.Source,
		ProofKind:          evidence.ProofKind,
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := rechargeStore.CreateReceipt(receipt); err != nil {
		return err
	}
	return nil
}

func (s *Service) recordException(
	tx paymentcontract.Transaction,
	rechargeStore gptcontract.Store,
	lockedPayment *paymentdomain.Payment,
	parent *orderdomain.Order,
	task *gptdomain.Task,
	evidence paymentcontract.EpayEvidence,
	amount decimal.Decimal,
	currency string,
	exceptionCode string,
	markPaid bool,
	existing *gptdomain.Receipt,
) error {
	now := time.Now().UTC()

	lockedPayment.ExceptionCode = exceptionCode
	lockedPayment.UpdatedAt = now
	if markPaid {
		lockedPayment.Status = constants.PaymentStatusSuccess
		lockedPayment.PaidAt = &now
		lockedPayment.ProviderRef = strings.TrimSpace(evidence.TradeNo)
	}
	lockedPayment.ProviderPayload = mergeEvidenceSnapshot(lockedPayment.ProviderPayload, evidence)
	if err := tx.Payments().Update(lockedPayment); err != nil {
		return err
	}

	// 同一交易号已有实收记录（跨笔/跨单冻结）时不重复落库，仅冻结标记。
	if existing != nil {
		return nil
	}
	receipt := &gptdomain.Receipt{
		Provider:        constants.PaymentProviderEpay,
		MerchantAccount: strings.TrimSpace(evidence.MerchantID),
		ChannelTradeNo:  strings.TrimSpace(evidence.TradeNo),
		GatewayOrderNo:  evidence.GatewayOrderNo,
		PaymentID:       &lockedPayment.ID,
		OrderID:         &parent.ID,
		Amount:          money.FromDecimal(amount),
		Currency:        currency,
		EvidenceSource:  evidence.Source,
		ProofKind:       evidence.ProofKind,
		Disposition:     gptdomain.ReceiptDispositionException,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := rechargeStore.CreateReceipt(receipt); err != nil {
		return err
	}
	return nil
}

func snapshotString(payment *paymentdomain.Payment, key string) string {
	if payment == nil || payment.ProviderPayload == nil {
		return ""
	}
	value, _ := payment.ProviderPayload[key].(string)
	return strings.TrimSpace(value)
}

func mergeEvidenceSnapshot(payload jsonmap.JSON, evidence paymentcontract.EpayEvidence) jsonmap.JSON {
	merged := jsonmap.JSON{}
	for k, v := range payload {
		merged[k] = v
	}
	merged["receipt_source"] = evidence.Source
	merged["receipt_proof_kind"] = evidence.ProofKind
	return merged
}
