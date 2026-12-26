package gptrecharge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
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
	// ErrRechargeReceiptConflict 同一渠道交易号上存在互相矛盾的证据：该行已被持久标记为
	// conflict，人工确认归属之前，回调与主动查询两侧的重放一律按此哨兵拒绝（缺陷 1A）。
	ErrRechargeReceiptConflict = errors.New("gpt recharge receipt evidence conflict")
	// ErrRechargeTradeStatusUnexpected 渠道回传了已完成但**不是** ZPay 契约成功值的状态
	// （如 TRADE_FINISHED）。这类通知不能当成功入账，也不能当无效证据丢弃，只能待核。
	ErrRechargeTradeStatusUnexpected = errors.New("gpt recharge trade status not contractual success")
)

// rechargeContractTradeStatus 是 ZPay 文档（第 237/505 行）唯一认可的成功状态：
// "trade_status 支付状态 String 只有 TRADE_SUCCESS 是成功"。V1 通用易支付语义里的
// TRADE_FINISHED 属于支付宝原生状态，不能套到 ZPay 上（缺陷 18）。
const rechargeContractTradeStatus = constants.EpayTradeStatusSuccess

// ApplyRechargeReceipt 在同一事务内完成证据复核、实收归属或可信异常登记。
// 回调（验签）与查单（key 鉴权）两条证据路径共用本方法与同一记账事务。
// 验签通过但缺交易号 / 无法归单 / 歧义的可信通知，先落待核证据行（指纹去重、
// 不产生 attributed 收款行），再按原哨兵拒绝。
func (s *Service) ApplyRechargeReceipt(ctx context.Context, evidence paymentcontract.EpayEvidence) (*paymentdomain.Payment, error) {
	// 总开关只拦新收款（StartRechargePayment）。已发出支付链接的订单，其回调/查单
	// 证据仍必须能核对入账，否则关一次开关就把在途资金变成孤儿（缺陷 14）。
	if err := validateRechargeReceiptFacts(evidence); err != nil {
		if errors.Is(err, ErrRechargeTradeStatusUnexpected) && isCompletedTradeStatus(evidence.Status) {
			// 签名/鉴权通过、渠道自称已完成，但不是 ZPay 契约成功值：钱可能真到了，
			// 却无法据此入账。落待核证据行交财务核对，绝不标记支付成功（缺陷 18）。
			if pendingErr := s.recordPendingEvidence(evidence, "unexpected_trade_status"); pendingErr != nil {
				return nil, pendingErr
			}
			return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, err)
		}
		return nil, err
	}

	lookup, ok := any(s.paymentStore).(paymentcontract.RechargePaymentLookup)
	if !ok {
		// 缺能力拒绝并告警，绝不回退通用 GetByGatewayOrderNo 或按最新记录认领。
		return nil, ErrRechargeLookupMissing
	}
	attempt, err := lookup.FindRechargeAttempt(evidence.GatewayOrderNo)
	if err != nil {
		if errors.Is(err, paymentcontract.ErrRechargeAttemptAmbiguous) {
			_ = s.recordPendingEvidence(evidence, "ambiguous")
			return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, ErrRechargeAttemptAmbiguous)
		}
		return nil, ErrRechargeUpdateFailed
	}
	if attempt == nil {
		if err := s.recordPendingEvidence(evidence, "unmatched"); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, ErrRechargeAttemptNotFound)
	}
	if strings.TrimSpace(evidence.TradeNo) == "" {
		if err := s.recordPendingEvidence(evidence, "missing_trade_no"); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, ErrRechargeReceiptInvalid)
	}

	var applied *paymentdomain.Payment
	err = s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		payment, txErr := s.applyReceiptInTx(tx, rechargePort.Recharge(), attempt, evidence)
		if txErr != nil {
			return txErr
		}
		applied = payment
		return nil
	})
	var conflict *receiptEvidenceConflict
	if errors.As(err, &conflict) {
		// 记账事务已回滚：冲突标记必须在**另一个事务**里提交，否则"拒绝返回时标记已提交"
		// 这条硬要求无从成立（缺陷 1A 三次修复的共同失效点）。
		if markErr := s.commitReceiptConflict(conflict); markErr != nil {
			return nil, markErr
		}
		return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, ErrRechargeReceiptConflict)
	}
	return applied, err
}

// receiptEvidenceConflict 是事务内发现"同号待核行与本次证据互相矛盾"时带出事务的信号：
// 它携带落库所需的待核行 ID 与本次观测（差异金额 + 脱敏来源 + 时间），由
// ApplyRechargeReceipt 在记账事务回滚之后单独提交为 conflict 处置。
type receiptEvidenceConflict struct {
	receiptID   uint
	amount      decimal.Decimal
	evidenceRef string
	auditReason string
	cause       error
}

func (e *receiptEvidenceConflict) Error() string {
	return "recharge receipt evidence conflict: " + e.cause.Error()
}

func (e *receiptEvidenceConflict) Unwrap() error { return e.cause }

// commitReceiptConflict 在独立事务里把待核行标记为 conflict 并提交。条件更新未命中说明
// 并发路径已把这行处置成别的结论（例如同时被转正），此时不改写、按"重查后重试"拒绝。
func (s *Service) commitReceiptConflict(conflict *receiptEvidenceConflict) error {
	if conflict == nil || conflict.receiptID == 0 {
		return ErrRechargeReceiptConflict
	}
	conflictAmount := money.FromDecimal(conflict.amount)
	marked := false
	err := s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		hit, markErr := rechargePort.Recharge().MarkPendingReceiptConflict(conflict.receiptID, &gptdomain.Receipt{
			AuditReason:         conflict.auditReason,
			ConflictAmount:      &conflictAmount,
			ConflictEvidenceRef: conflict.evidenceRef,
			UpdatedAt:           time.Now().UTC(),
		})
		if markErr != nil {
			return markErr
		}
		marked = hit
		return nil
	})
	if err != nil {
		return err
	}
	if !marked {
		return ErrRechargeAttemptConflict
	}
	logger.Errorw("gpt_recharge_receipt_conflict_recorded",
		"receipt_id", conflict.receiptID,
		"evidence_ref", conflict.evidenceRef,
	)
	return nil
}

// recordPendingEvidence 落一条待核证据行：脱敏（只保留渠道 / 商户 / 网关单号 / 金额 /
// 币种 / 证据等级，不存付款人联系方式或 IP），按证据指纹去重；重复通知不重复落行。
// 待核行 disposition 为 pending_evidence，绝不参与实收归属或退款判断。
func (s *Service) recordPendingEvidence(evidence paymentcontract.EpayEvidence, reason string) error {
	channelTradeNo := strings.TrimSpace(evidence.TradeNo)
	if channelTradeNo == "" {
		channelTradeNo = "FP:" + evidenceFingerprint(evidence)
	}
	return s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		recharge := rechargePort.Recharge()
		existing, err := recharge.GetReceiptByTrade(constants.PaymentProviderEpay, strings.TrimSpace(evidence.MerchantID), channelTradeNo)
		if err != nil {
			return err
		}
		if existing != nil {
			return nil
		}
		// 金额统一走全站定点口径解析：validateRechargeReceiptFacts 已先校验，这里再
		// 用同一入口取值，避免两处口径漂移或直接吃 exponent 写法。
		amount, err := money.ParseFixed2(evidence.AmountRaw)
		if err != nil {
			return ErrRechargeReceiptInvalid
		}
		receipt := gptdomain.Receipt{
			Provider:        constants.PaymentProviderEpay,
			MerchantAccount: strings.TrimSpace(evidence.MerchantID),
			ChannelTradeNo:  channelTradeNo,
			GatewayOrderNo:  strings.TrimSpace(evidence.GatewayOrderNo),
			Amount:          amount,
			Currency:        strings.TrimSpace(evidence.Currency),
			EvidenceSource:  evidence.Source,
			ProofKind:       evidence.ProofKind,
			Disposition:     gptdomain.ReceiptDispositionPendingEvidence,
			AuditReason:     reason,
		}
		if err := recharge.CreateReceipt(&receipt); err != nil {
			return err
		}
		logger.Warnw("gpt_recharge_evidence_pending",
			"gateway_order_no", strings.TrimSpace(evidence.GatewayOrderNo),
			"receipt_id", receipt.ID,
			"trade_no", channelTradeNo,
			"reason", reason,
			"proof_kind", evidence.ProofKind,
		)
		return nil
	})
}

// evidenceFingerprint 由规范化后的证据字段计算短指纹；缺交易号时作为去重键使用。
// 不包含付款人联系方式 / IP 等敏感字段。
func evidenceFingerprint(evidence paymentcontract.EpayEvidence) string {
	fields := []string{
		strings.TrimSpace(evidence.MerchantID),
		strings.TrimSpace(evidence.GatewayOrderNo),
		strings.TrimSpace(evidence.TradeNo),
		strings.TrimSpace(evidence.AmountRaw),
		strings.TrimSpace(evidence.Currency),
		strings.TrimSpace(evidence.PaymentType),
		strings.TrimSpace(evidence.Source),
		strings.TrimSpace(evidence.ProofKind),
		strings.TrimSpace(evidence.Status),
	}
	sum := sha256.Sum256([]byte(strings.Join(fields, "|")))
	return hex.EncodeToString(sum[:16])
}

// orphanRecoveryPageSize 孤儿回收单页主键游标步长。
const orphanRecoveryPageSize = 50

// RecoverOrphanReceipts 补偿扫描：回收"支付已 Success 但无 attributed 收款行"的孤儿
// 充值支付。按主键游标分页、幂等可重入：归属成功后 attributed 收款行存在，下一轮扫描
// 自动排除；归属失败保持原状，下轮重试。Redis 不参与本扫描，归属事务外不持有 Redis 句柄。
func (s *Service) RecoverOrphanReceipts(ctx context.Context) error {
	// 孤儿回收属于存量核对：关闭总开关后仍要补扫"钱已到但没落归属"的收款行，
	// 否则停售期正好让这些款无人认领（缺陷 14）。
	lookup, ok := any(s.paymentStore).(paymentcontract.RechargePaymentLookup)
	if !ok {
		return ErrRechargeLookupMissing
	}
	afterID := uint(0)
	for {
		page, err := lookup.ListOrphanRechargePayments(afterID, orphanRecoveryPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			payment := &page[i]
			afterID = payment.ID
			if s.verifier == nil {
				continue
			}
			raw, err := s.channelQueryConfig(payment)
			if err != nil {
				continue
			}
			evidence, err := s.verifier.QueryRecharge(ctx, raw, payment.GatewayOrderNo)
			if err != nil {
				continue
			}
			if _, err := s.ApplyRechargeReceipt(ctx, evidence); err != nil {
				continue
			}
		}
		if len(page) < orphanRecoveryPageSize {
			break
		}
	}
	return nil
}

// RecheckRechargePayment 按既有支付尝试的持久化网关单号主动查单并复用实收事务。
// 查单结果不明时返回错误，调用方不得据此确认收款；查单命中后与回调走同一归属规则。
func (s *Service) RecheckRechargePayment(ctx context.Context, paymentID uint) error {
	// 见 ApplyRechargeReceipt：主动查单属于存量核对能力，不受总开关影响。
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
	if attempt.ProviderType != constants.PaymentProviderEpay ||
		attempt.ChannelType != constants.PaymentChannelTypeAlipay {
		return ErrRechargeChannelMismatch
	}
	// 渠道停用只代表不能再下新单；已发生的支付尝试仍必须能按原渠道身份核对，
	// 否则停用渠道等于把在途款挡在门外（缺陷 14）。类型不符仍是硬拒绝。
	raw, err := s.channelQueryConfig(attempt)
	if err != nil {
		return err
	}
	evidence, err := s.verifier.QueryRecharge(ctx, raw, attempt.GatewayOrderNo)
	if err != nil {
		return err
	}
	_, err = s.ApplyRechargeReceipt(ctx, evidence)
	return err
}

// RecheckRechargePaymentByOrder 按父订单号定位最近一笔未成功支付尝试主动查单；
// 已成功的历史尝试不重复查单。订单无在途尝试返回 ErrRechargeAttemptNotFound。
//
// 归属校验是前置条件（缺陷 36）：此前只按公开单号定位就直接外呼网关，任何浏览器
// 拿到单号都能让服务端替它打一次真实查单。判定口径与 StartRechargePayment 相同
// （站点 + 浏览器摘要），未通过则一行网关请求都不发。
func (s *Service) RecheckRechargePaymentByOrder(ctx context.Context, orderID uint, browserDigest []byte) error {
	// 见 ApplyRechargeReceipt：按原单查证是存量能力，不受总开关影响。
	if orderID == 0 {
		return ErrRechargeInvalid
	}
	actorDigest := strings.TrimSpace(string(browserDigest))
	if actorDigest == "" {
		return ErrRechargeAccessVersion
	}
	if err := s.assertOwnsRechargeOrder(orderID, actorDigest); err != nil {
		return err
	}
	// 读库失败不是"查无此单"：并进 404 会把存储故障伪装成正常业务拒绝，让真实漏账
	// 一直没人发现。原样上抛，由传输层按服务端错误应答并留痕（复审 N3）。
	payments, err := s.paymentStore.ListByOrderID(orderID)
	if err != nil {
		return fmt.Errorf("list recharge payments of order %d: %w", orderID, err)
	}
	targetID := uint(0)
	for i := range payments {
		item := payments[i]
		if item.Status == constants.PaymentStatusSuccess {
			continue
		}
		if targetID == 0 || item.ID > targetID {
			targetID = item.ID
		}
	}
	if targetID == 0 {
		return ErrRechargeAttemptNotFound
	}
	return s.RecheckRechargePayment(ctx, targetID)
}

// assertOwnsRechargeOrder 复核调用方是否为该充值父单的持有人：唯一子单、gpt_recharge
// 类型、任务归属父单、站点 + 浏览器摘要相符。只读事务，不产生任何副作用。
//
// 与 StartRechargePayment 的归属判定同口径；两处都按摘要判定，任何一侧改回按任务
// CAS 版本判定都会被各自的测试抓住（缺陷 35/36）。
//
// 这里只认身份事实，不校验父单状态 / 有效期 / 币种：按原单查证是核对"已经发生的事实"，
// 单已取消、已过期或已交付仍可能有一笔真实的迟到款需要归属，用业务状态提前拦截等于
// 把在途资金挡在门外（缺陷 14 的同一取舍）。状态与金额真伪由 ApplyRechargeReceipt
// 的实收事务裁决，不在这里重复。
func (s *Service) assertOwnsRechargeOrder(orderID uint, digest string) error {
	return s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		children, err := tx.Orders().ListChildren(orderID)
		if err != nil || len(children) != 1 {
			return ErrRechargeInvalid
		}
		child := children[0]
		if child.BizType != constants.FulfillmentTypeGPTRecharge {
			return ErrRechargeInvalid
		}
		task, err := rechargePort.Recharge().GetTaskByChildOrderID(child.ID)
		if err != nil || task == nil {
			return ErrRechargeInvalid
		}
		if task.ParentOrderID == nil || *task.ParentOrderID != orderID {
			return ErrRechargeInvalid
		}
		// 资金与交付前置：摘要不符或库里摘要为空一律拒绝，绝不放行匿名调用。
		if task.BrowserDigest == "" || task.BrowserDigest != digest {
			return ErrRechargeAccessVersion
		}
		return nil
	})
}

// channelQueryConfig 按原尝试绑定的渠道载入完整易支付网关配置，供主动查单复用。
//
// 查单与建单必须是同一份渠道身份：商户号、接口版本、商户密钥 / 平台公钥、网关地址
// 与回调地址都参与签名校验。只拼商户号与版本会让真实适配器在发请求前就因缺 key
// 校验失败，漏通知、超时恢复、过期前复核与孤儿补偿全部退化为静默跳过（缺陷 04）。
// 返回渠道配置的副本，密钥只交给支付网关适配器，不进入充值商户请求与日志。
func (s *Service) channelQueryConfig(attempt *paymentdomain.Payment) (jsonmap.JSON, error) {
	if s.channelStore == nil || attempt == nil {
		return nil, ErrRechargeChannel
	}
	channel, err := s.channelStore.GetByID(attempt.ChannelID)
	if err != nil {
		return nil, ErrRechargeChannel
	}
	if channel == nil {
		return nil, ErrRechargeChannel
	}
	// 尝试被记在这个渠道上，却拿不到同类型渠道：宁可拒查，也不要用别的网关身份去问。
	if !strings.EqualFold(channel.ProviderType, constants.PaymentProviderEpay) ||
		!strings.EqualFold(channel.ChannelType, constants.PaymentChannelTypeAlipay) ||
		channel.ProviderType != attempt.ProviderType ||
		channel.ChannelType != attempt.ChannelType {
		return nil, ErrRechargeChannelMismatch
	}
	// 签名密钥属于具体商户与版本：快照与当前渠道不一致说明尝试不是这份配置签发的，
	// 用当前密钥去查会验签失败或问到别的商户，一律拒查。
	merchantID := channelConfigString(channel.ConfigJSON, "merchant_id")
	channelVersion := channelConfigString(channel.ConfigJSON, "epay_version")
	if merchantID == "" || channelVersion != strings.TrimSpace(s.cfg.EpayVersion) {
		return nil, ErrRechargeChannel
	}
	if snapshot := snapshotString(attempt, "merchant_id"); snapshot != "" && snapshot != merchantID {
		return nil, ErrRechargeChannelMismatch
	}
	if snapshot := snapshotString(attempt, "epay_version"); snapshot != "" && snapshot != channelVersion {
		return nil, ErrRechargeChannelMismatch
	}
	gatewayURL := channelConfigString(channel.ConfigJSON, "gateway_url")
	if gatewayURL == "" {
		// 网关地址缺失时不能回退到充值商户地址：那是上游供货地址，不是支付网关。
		return nil, ErrRechargeChannel
	}
	// 查单必须问"当初下发的那个网关"（缺陷 N19）：同商户同版本仍可能被改指到另一个
	// 网关，问到别处的证据不属于本尝试。历史尝试没有网关快照时按既有商户 / 版本口径处理
	// （缺快照不比对），新尝试一律带快照。
	if snapshot := snapshotString(attempt, "gateway_url"); snapshot != "" && snapshot != gatewayURL {
		return nil, ErrRechargeChannelMismatch
	}
	raw := make(jsonmap.JSON, len(channel.ConfigJSON))
	for key, value := range channel.ConfigJSON {
		raw[key] = value
	}
	return raw, nil
}

func channelConfigString(config jsonmap.JSON, key string) string {
	if config == nil {
		return ""
	}
	value, _ := config[key].(string)
	return strings.TrimSpace(value)
}

// validateRechargeReceiptFacts 校验证据除交易号以外的硬事实：商户 / 网关单号 / 支付类型 /
// 金额 / 币种 / 证据等级 / 状态。交易号允许为空——缺交易号的可信通知先落待核证据行。
func validateRechargeReceiptFacts(evidence paymentcontract.EpayEvidence) error {
	if strings.TrimSpace(evidence.MerchantID) == "" ||
		strings.TrimSpace(evidence.GatewayOrderNo) == "" ||
		strings.TrimSpace(evidence.PaymentType) == "" ||
		strings.TrimSpace(evidence.AmountRaw) == "" ||
		strings.TrimSpace(evidence.Currency) == "" ||
		strings.TrimSpace(evidence.Source) == "" ||
		strings.TrimSpace(evidence.ProofKind) == "" ||
		strings.TrimSpace(evidence.Status) == "" {
		return ErrRechargeReceiptInvalid
	}
	switch evidence.ProofKind {
	case paymentcontract.EpayProofCallbackMD5Signed, paymentcontract.EpayProofCallbackRSASigned,
		paymentcontract.EpayProofQueryKeyAuthenticated, paymentcontract.EpayProofQueryRSASigned:
	default:
		return ErrRechargeReceiptInvalid
	}
	if !money.IsValidFixed2(evidence.AmountRaw) {
		return ErrRechargeReceiptInvalid
	}
	switch strings.TrimSpace(evidence.Status) {
	case rechargeContractTradeStatus:
	default:
		// 非契约成功值（含 TRADE_FINISHED / TRADE_CLOSED / WAIT_BUYER_PAY）：一律不得
		// 当成功放行。已完成类状态由调用方落待核证据行，其余按无效证据拒绝。
		return ErrRechargeTradeStatusUnexpected
	}
	if !strings.EqualFold(evidence.PaymentType, constants.PaymentChannelTypeAlipay) {
		return ErrRechargeChannelMismatch
	}
	return nil
}

// isCompletedTradeStatus 判断渠道状态是否属于"已完成"一类（钱可能已到账）：
// 只有这类状态值得落待核证据行；未付款 / 已关闭的重复通知不应产生待核记录。
func isCompletedTradeStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case constants.EpayTradeStatusSuccess, constants.AlipayTradeStatusFinished:
		return true
	default:
		return false
	}
}

// pendingEvidenceConflict 核对"同号待核行"与本次可信证据是否逐项一致（缺陷 N09 / R01）。
// 商户与渠道流水由查询键（provider + merchant + channel_trade_no）保证一致；网关单号、
// 金额、币种必须逐项相符。同一条渠道流水对应两个本站网关号，说明两份证据互相矛盾：
// 此时既不转正也不登记异常，原待核行原样保留交人工核对，任务、支付与订单状态都不推进。
func pendingEvidenceConflict(pending *gptdomain.Receipt, evidence paymentcontract.EpayEvidence, amount decimal.Decimal, currency string) error {
	if pending == nil {
		return ErrRechargeReceiptInvalid
	}
	if strings.TrimSpace(pending.GatewayOrderNo) != strings.TrimSpace(evidence.GatewayOrderNo) {
		return ErrRechargeReceiptInvalid
	}
	if !pending.Amount.Decimal.Equal(amount) {
		return ErrRechargeReceiptInvalid
	}
	if !strings.EqualFold(pending.Currency, currency) {
		return ErrRechargeReceiptInvalid
	}
	return nil
}

func (s *Service) applyReceiptInTx(
	tx paymentcontract.Transaction,
	rechargeStore gptcontract.Store,
	attempt *paymentdomain.Payment,
	evidence paymentcontract.EpayEvidence,
) (*paymentdomain.Payment, error) {
	parent, err := tx.Orders().GetByIDForUpdate(attempt.OrderID)
	if err != nil || parent == nil {
		return nil, ErrRechargeInvalid
	}
	if parent.ParentID != nil || parent.BizType != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeInvalid
	}

	children, err := tx.Orders().ListChildren(parent.ID)
	if err != nil || len(children) != 1 {
		return nil, ErrRechargeInvalid
	}
	lockedChild, err := tx.Orders().GetByIDForUpdate(children[0].ID)
	if err != nil || lockedChild == nil {
		return nil, ErrRechargeInvalid
	}
	if lockedChild.ParentID == nil || *lockedChild.ParentID != parent.ID ||
		lockedChild.BizType != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeInvalid
	}

	items, err := tx.Orders().ListItemsByOrderID(lockedChild.ID)
	if err != nil || len(items) != 1 {
		return nil, ErrRechargeInvalid
	}
	item := items[0]
	if item.FulfillmentType != constants.FulfillmentTypeGPTRecharge || item.Quantity != 1 {
		return nil, ErrRechargeInvalid
	}
	// 验款只用订单明细快照与支付快照核对：商品下架或后台换了充值商品只影响新售，
	// 历史单的钱已经到账就必须能入账（缺陷 N12）。当前配置只在下单与发起支付时生效。

	task, err := rechargeStore.GetTaskByChildOrderID(lockedChild.ID)
	if err != nil || task == nil {
		return nil, ErrRechargeInvalid
	}
	if task.ParentOrderID == nil || *task.ParentOrderID != parent.ID {
		return nil, ErrRechargeInvalid
	}

	lockedPayment, err := tx.Payments().GetByIDForUpdate(attempt.ID)
	if err != nil || lockedPayment == nil {
		return nil, ErrRechargeInvalid
	}
	if lockedPayment.OrderID != parent.ID {
		return nil, ErrRechargeInvalid
	}
	if lockedPayment.ProviderType != constants.PaymentProviderEpay ||
		lockedPayment.ChannelType != constants.PaymentChannelTypeAlipay {
		return nil, ErrRechargeChannelMismatch
	}
	if lockedPayment.PaymentAttemptKey == nil ||
		*lockedPayment.PaymentAttemptKey != lockedPayment.GatewayOrderNo ||
		lockedPayment.GatewayOrderNo != evidence.GatewayOrderNo {
		return nil, ErrRechargeInvalid
	}
	if snapshotString(lockedPayment, "biz_type") != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeInvalid
	}
	if snapshotString(lockedPayment, "merchant_id") != strings.TrimSpace(evidence.MerchantID) {
		return nil, ErrRechargeChannelMismatch
	}

	channel, err := tx.PaymentChannels().GetByID(lockedPayment.ChannelID)
	if err != nil || channel == nil {
		return nil, ErrRechargeChannel
	}
	// 停用渠道仍要能核对已发生的实收（缺陷 14）；渠道类型与商户快照仍 fail-closed 校验。
	if channel.ProviderType != constants.PaymentProviderEpay ||
		channel.ChannelType != constants.PaymentChannelTypeAlipay {
		return nil, ErrRechargeChannelMismatch
	}

	// 与实收入口共用定点口径：拒绝指数 / 三位小数等"能解析但语义不合法"的写法。
	parsedAmount, err := money.ParseFixed2(evidence.AmountRaw)
	if err != nil || parsedAmount.IsZero() {
		return nil, ErrRechargeReceiptInvalid
	}
	amount := parsedAmount.Decimal
	currency := strings.ToUpper(strings.TrimSpace(evidence.Currency))
	if currency != strings.ToUpper(lockedPayment.Currency) {
		return nil, ErrRechargeCurrencyMismatch
	}

	existing, err := rechargeStore.GetReceiptByTrade(
		constants.PaymentProviderEpay, strings.TrimSpace(evidence.MerchantID), evidence.TradeNo)
	if err != nil {
		return nil, ErrRechargeUpdateFailed
	}

	// 待核证据行（unexpected_trade_status / unmatched / ambiguous / missing_trade_no）从未
	// 归属任何支付或父单，把它当成"已归属他单"会让同号后续真实成功被误判跨单冲突：
	// 冻结本单、返回无错误却始终不归属（缺陷 N09）。这里先把它摘出来单独核对：
	// 只有金额与币种与本笔可信证据逐项一致才允许后续转正；不一致说明渠道对同一
	// 交易号给了两种金额，待核行原样保留（可人工核对），本笔按待核冲突拒绝。
	var pendingReceipt *gptdomain.Receipt
	if existing != nil && receiptEvidenceConflictMarked(existing) {
		// 持久冲突标记是硬闸：这行已被判过"同一交易号证据互相矛盾"，人工确认归属之前，
		// 任何一侧的重放（回调 / 查单 / 孤儿扫描）都不得推进订单、也不得改写这行。
		// 标记在库里，所以进程重启、换一条入口、隔天重放都逃不掉（缺陷 1A）。
		logger.Warnw("gpt_recharge_receipt_conflict_blocked",
			"order_no", parent.OrderNo,
			"task_id", task.ID,
			"receipt_id", existing.ID,
			"trade_no", strings.TrimSpace(evidence.TradeNo),
			"evidence_source", strings.TrimSpace(evidence.Source),
		)
		return nil, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeEvidencePending, ErrRechargeReceiptConflict)
	}
	if existing != nil && existing.Disposition == gptdomain.ReceiptDispositionPendingEvidence {
		if conflict := pendingEvidenceConflict(existing, evidence, amount, currency); conflict != nil {
			logger.Warnw("gpt_recharge_pending_evidence_conflict",
				"order_no", parent.OrderNo,
				"task_id", task.ID,
				"receipt_id", existing.ID,
				"trade_no", strings.TrimSpace(evidence.TradeNo),
				"pending_gateway_order_no", strings.TrimSpace(existing.GatewayOrderNo),
				"evidence_gateway_order_no", strings.TrimSpace(evidence.GatewayOrderNo),
				"pending_amount", existing.Amount.String(),
				"evidence_amount", amount.String(),
			)
			// 冲突结论必须落库：带着待核行 ID 与本次观测冒出事务，由调用方在回滚之后
			// 单独提交（缺陷 1A——把冲突表达成纯 error 会被记账事务一起回滚掉）。
			return nil, &receiptEvidenceConflict{
				receiptID:   existing.ID,
				amount:      amount,
				evidenceRef: receiptConflictEvidenceRef(evidence, time.Now().UTC()),
				auditReason: conflictAuditReason(existing.AuditReason),
				cause:       conflict,
			}
		}
		pendingReceipt = existing
	}

	// 同一交易号已归属另一笔尝试/另一父单：无论本单当前处于什么状态，
	// 冻结差异、不改原归属、不重复落库。
	if existing != nil && pendingReceipt == nil &&
		(existing.PaymentID == nil || *existing.PaymentID != lockedPayment.ID ||
			existing.OrderID == nil || *existing.OrderID != parent.ID) {
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, true, existing)
	}

	switch {
	case lockedPayment.Status == constants.PaymentStatusSuccess:
		// 待核证据行不算"本交易号已有实收"：它与本次可信证据逐项一致时按孤儿补归属
		// 处理，并在落账同一个事务里原子转正（缺陷 N09）。
		if existing == nil || pendingReceipt != nil {
			// 无本交易号实收行：先区分孤儿支付（Success 但无任何 attributed 实收行，
			// 补同一归属事务）与迟到重复款（已有首笔归属，另落异常行）。
			receipts, err := rechargeStore.ListReceiptsByOrderID(parent.ID)
			if err != nil {
				return nil, ErrRechargeUpdateFailed
			}
			hasAttributed := false
			for _, r := range receipts {
				if r != nil && r.Disposition == gptdomain.ReceiptDispositionAttributed {
					hasAttributed = true
					break
				}
			}
			if !hasAttributed {
				// 补归属也必须核父子单与任务的当前资格（缺陷 N02）：父单已取消 / 已付、
				// 子单或任务不在待付，都是不一致的存量状态，只能留待核证据，不能借
				// "缺收款行"把已关闭的订单改回已付、再把任务推进到待授权。
				switch {
				case parent.Status == constants.OrderStatusCanceled || task.Status == gptdomain.StatusClosed:
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, constants.PaymentExceptionClosedOrderSucceeded, true, false, existing)
				case parent.Status == constants.OrderStatusPaid || parent.PaidAt != nil:
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, constants.PaymentExceptionRechargeDuplicate, true, false, existing)
				case parent.Status != constants.OrderStatusPendingPayment ||
					lockedChild.Status != constants.OrderStatusPendingPayment ||
					task.Status != gptdomain.StatusPendingPayment:
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, false, existing)
				}
				// 补归属与正常归属同一套资格检查：已被替代的尝试、金额不等于本笔应付
				// 快照、原交易号被改成另一条流水，一律只留异常证据、不推进任务。
				if lockedPayment.SupersededAt != nil {
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, constants.PaymentExceptionSupersededSucceeded, false, false, existing)
				}
				// 已有同号待核行时必须把**核对过的原行**传下去：它要按条件更新转成异常款并
				// 绑定原支付与父单；传 nil 会另起一行、撞唯一索引，原行永远停在待核且进不了
				// 异常款（缺陷 1B / S05）。没有待核行（existing == nil）时 pendingReceipt 为
				// nil，仍按新建异常行处理。
				if !amount.Equal(lockedPayment.Amount.Decimal) {
					code := constants.PaymentExceptionRechargeAmountMismatch
					if amount.LessThan(lockedPayment.Amount.Decimal) {
						code = constants.PaymentExceptionUnderpaidSucceeded
					}
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, code, true, false, pendingReceipt)
				}
				if ref := boundChannelRef(lockedPayment); ref != "" &&
					ref != strings.TrimSpace(evidence.TradeNo) {
					return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
						evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, true, false, pendingReceipt)
				}
				return s.recordAttributed(tx, rechargeStore, lockedPayment, parent, lockedChild, task,
					evidence, amount, currency, pendingReceipt)
			}
			// 同网关单号第二笔不同交易号，原单已归属：重复款登记异常。
			// 该交易号若已有待核行（先待核再成功），把同一行转成异常实收，
			// 否则会撞唯一索引、第二笔永远停在 pending_evidence（缺陷 N09 / R01）。
			return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
				evidence, amount, currency, constants.PaymentExceptionRechargeDuplicate, true, false, existing)
		}
		// 既有行是同一尝试已登记的异常/重复款（不是主款实收）：同一交易号又出现另一种
		// 金额或币种，只说明这条异常流水自身的事实不稳定，不足以证明主款有风险。差异
		// 金额与来源单独留在该异常行上，任务与主款都不动（缺陷 N10）。主款（attributed）
		// 自身金额冲突仍在下面按原路冻结。
		if receiptSelfConflictApplies(existing.Disposition) {
			return s.recordReceiptAmountConflict(rechargeStore, lockedPayment, parent, evidence, amount, currency, existing)
		}
		if !existing.Amount.Decimal.Equal(amount) || !strings.EqualFold(existing.Currency, currency) {
			// 同一笔尝试迟到事实与既有实收不符：冻结差异，不回退、不覆盖，并冻结任务——
			// 否则任务仍可授权 / 领取 / 提交，用对不上账的金额履约。
			return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
				evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, true, existing)
		}
		// 幂等回放：证据与既有实收一致，不重复落库。
		return lockedPayment, nil

	case parent.Status == constants.OrderStatusCanceled || task.Status == gptdomain.StatusClosed:
		// 闭单先赢：迟到实收只登记异常，不重开、不重占卡、不履约。
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionClosedOrderSucceeded, true, false, existing)

	case lockedPayment.SupersededAt != nil:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionSupersededSucceeded, false, false, existing)

	case parent.Status == constants.OrderStatusPaid || parent.PaidAt != nil:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeDuplicate, true, false, existing)

	case parent.Status != constants.OrderStatusPendingPayment || task.Status != gptdomain.StatusPendingPayment:
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, constants.PaymentExceptionRechargeFrozen, false, false, existing)

	case !amount.Equal(lockedPayment.Amount.Decimal):
		code := constants.PaymentExceptionRechargeAmountMismatch
		if amount.LessThan(lockedPayment.Amount.Decimal) {
			code = constants.PaymentExceptionUnderpaidSucceeded
		}
		return s.recordException(tx, rechargeStore, lockedPayment, parent, task,
			evidence, amount, currency, code, false, false, existing)

	default:
		return s.recordAttributed(tx, rechargeStore, lockedPayment, parent, lockedChild, task,
			evidence, amount, currency, pendingReceipt)
	}
}

// receiptSelfConflictApplies 判定"既有实收行自身金额/币种与本次证据不符"这条短路是否适用于
// 该处置：只有异常/重复款行可以自证差异——差异金额与来源只落在这条行上，任务与主款都不动
// （缺陷 N10）。attributed 行走下面按原路冻结主款；pending_evidence 在更早处已被摘出、按
// 证据逐项核对后转正，本就不该到达这里。抽成函数是为了让这条防御边界能被单测钉住
// （N10 复审 O6：放宽成 role != attributed 时没有任何用例会红）。
func receiptSelfConflictApplies(disposition string) bool {
	return disposition == gptdomain.ReceiptDispositionException
}

// boundChannelRef 返回这条支付真正绑定过的渠道流水号。
// 历史跳转建单没有渠道 trade_no，曾把本站网关单号兜底写进 ProviderRef；那个值不是渠道
// 流水，不能当成"已绑定"，否则首次可信证据会被误判成"原交易号被改"（缺陷 N01）。
// 只在这里逐笔识别，绝不做批量清空。
func boundChannelRef(payment *paymentdomain.Payment) string {
	if payment == nil {
		return ""
	}
	ref := strings.TrimSpace(payment.ProviderRef)
	if ref == "" {
		return ""
	}
	if ref == strings.TrimSpace(payment.GatewayOrderNo) {
		return ""
	}
	if payment.PaymentAttemptKey != nil && ref == strings.TrimSpace(*payment.PaymentAttemptKey) {
		return ""
	}
	return ref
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
	pendingReceipt *gptdomain.Receipt,
) (*paymentdomain.Payment, error) {
	now := time.Now().UTC()

	// 归属是不可逆的账务动作，这里是唯一写入 attributed 收款行的地方：金额必须等于
	// 本笔支付的应付快照，原交易号只补空。任何调用方漏做前置检查都在此 fail-closed。
	if !amount.Equal(lockedPayment.Amount.Decimal) {
		return nil, ErrRechargeAmountMismatch
	}
	if ref := boundChannelRef(lockedPayment); ref != "" &&
		ref != strings.TrimSpace(evidence.TradeNo) {
		return nil, ErrRechargeReceiptInvalid
	}

	claimed, err := rechargeStore.Claim(
		task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusAwaitingAuth, now)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, ErrRechargeAttemptConflict
	}
	if err := rechargeStore.ClearPendingSlot(task.ID, now); err != nil {
		return nil, err
	}

	lockedPayment.Status = constants.PaymentStatusSuccess
	lockedPayment.PaidAt = &now
	// 首次可信证据是唯一绑定时机：空白或历史兜底的本站单号都改写成真实渠道流水。
	if boundChannelRef(lockedPayment) == "" {
		lockedPayment.ProviderRef = strings.TrimSpace(evidence.TradeNo)
	}
	lockedPayment.ExceptionCode = ""
	lockedPayment.UpdatedAt = now
	lockedPayment.ProviderPayload = mergeEvidenceSnapshot(lockedPayment.ProviderPayload, evidence)
	if err := tx.Payments().Update(lockedPayment); err != nil {
		return nil, err
	}

	online := money.FromDecimal(amount)
	orderUpdates := map[string]any{
		"status":             constants.OrderStatusPaid,
		"paid_at":            now,
		"online_paid_amount": online,
		"updated_at":         now,
	}
	if err := tx.Orders().UpdateStatus(parent.ID, constants.OrderStatusPaid, orderUpdates); err != nil {
		return nil, err
	}
	if err := tx.Orders().UpdateStatus(child.ID, constants.OrderStatusPaid, orderUpdates); err != nil {
		return nil, err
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
		AuditReason:        receiptAuditReason(evidence),
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	// 同号待核行在逐项一致前提下原子转正，而不是另建一行：唯一索引键是
	// (provider, merchant, channel_trade_no)，转正既保留原始待核事实的创建时间与
	// 指纹，也避免"待核行 + 实收行"两条同号记录并存（缺陷 N09）。
	if pendingReceipt != nil {
		promoted, err := rechargeStore.PromotePendingReceipt(pendingReceipt.ID, receipt)
		if err != nil {
			return nil, err
		}
		if !promoted {
			// 并发路径已把这行处置成别的结论：不覆盖，整体回滚交给调用方重查。
			return nil, ErrRechargeAttemptConflict
		}
		receipt.ID = pendingReceipt.ID
	} else if err := rechargeStore.CreateReceipt(receipt); err != nil {
		return nil, err
	}
	logger.Infow("gpt_recharge_receipt_attributed",
		"order_no", parent.OrderNo,
		"task_id", task.ID,
		"receipt_id", receipt.ID,
		"trade_no", strings.TrimSpace(evidence.TradeNo),
		"proof_kind", evidence.ProofKind,
	)
	return lockedPayment, nil
}

// promotedAuditReason 拼接"待核原始落因 + 本次异常结论"，两段都不丢。
func promotedAuditReason(pendingReason string, evidence paymentcontract.EpayEvidence) string {
	pending := strings.TrimSpace(pendingReason)
	current := receiptAuditReason(evidence)
	switch {
	case pending == "":
		return current
	case current == "":
		return pending
	case pending == current:
		return current
	default:
		return pending + " -> " + current
	}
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
	freezeTask bool,
	existing *gptdomain.Receipt,
) (*paymentdomain.Payment, error) {
	now := time.Now().UTC()

	lockedPayment.ExceptionCode = exceptionCode
	lockedPayment.UpdatedAt = now
	if markPaid {
		lockedPayment.Status = constants.PaymentStatusSuccess
		// 已持有首笔流水事实（provider_ref / paid_at）时保留原值，迟到或重复流水
		// 不得把首笔实收覆盖成 T2；本笔只另落异常实收行，供 T11 按原流水退款对账。
		if lockedPayment.ProviderRef == "" {
			lockedPayment.ProviderRef = strings.TrimSpace(evidence.TradeNo)
		}
		if lockedPayment.PaidAt == nil {
			lockedPayment.PaidAt = &now
		}
	}
	lockedPayment.ProviderPayload = mergeEvidenceSnapshot(lockedPayment.ProviderPayload, evidence)
	if err := tx.Payments().Update(lockedPayment); err != nil {
		return nil, err
	}
	if freezeTask {
		// 同一流水号的实收事实互相矛盾：冻结任务，与本笔异常证据同事务提交，使旧领取 /
		// 授权 / 提交 / 落账全部失效；冻结失败即整体回滚，不允许"记了异常却仍可履约"。
		// 已有同交易号实收行时下面会提前返回，冻结必须放在该返回之前。
		frozen, err := rechargeStore.FreezeTask(task, gptcontract.FreezeReasonReceiptConflict,
			strings.TrimSpace(evidence.TradeNo), now)
		if err != nil {
			return nil, err
		}
		if !frozen {
			// 冻结 CAS 未命中说明任务已被并发推进：此时若只记异常不冻上，就是用对不上
			// 账的金额继续履约。整体回滚，交给调用方重查后重试。
			return nil, gptcontract.ErrFreezeNotApplied
		}
	}

	// 同号待核行（unmatched / ambiguous / missing_trade_no / unexpected_trade_status 落下）
	// 从未归属任何支付或父单：本笔可信证据要登记异常，就必须把这行原子转成异常实收行，
	// 而不是当成"已归属他单"静默返回——否则迟到款 / 重复款永远停在 pending_evidence，
	// 既绑不上原支付与订单，也无法进入原路退款（缺陷 N09 / R01）。
	if existing != nil && existing.Disposition == gptdomain.ReceiptDispositionPendingEvidence {
		promoted, err := rechargeStore.PromotePendingReceiptToException(existing.ID, &gptdomain.Receipt{
			PaymentID:      &lockedPayment.ID,
			OrderID:        &parent.ID,
			GatewayOrderNo: strings.TrimSpace(evidence.GatewayOrderNo),
			EvidenceSource: evidence.Source,
			ProofKind:      evidence.ProofKind,
			Disposition:    gptdomain.ReceiptDispositionException,
			// 保留"当初为什么进待核"（unmatched / ambiguous / missing_trade_no /
			// unexpected_trade_status），把本次异常结论追加在后面：事后复核要能看到
			// 完整因果链，而不是只剩最后一次证据的形态（复审 R01-O1）。
			AuditReason: promotedAuditReason(existing.AuditReason, evidence),
			UpdatedAt:   now,
		})
		if err != nil {
			return nil, err
		}
		if !promoted {
			// 并发路径已把这行处置成别的结论：不覆盖，整体回滚交给调用方重查。
			return nil, ErrRechargeAttemptConflict
		}
		logger.Errorw("gpt_recharge_receipt_exception",
			"order_no", parent.OrderNo,
			"task_id", task.ID,
			"receipt_id", existing.ID,
			"trade_no", strings.TrimSpace(evidence.TradeNo),
			"exception_code", exceptionCode,
			"promoted_from_pending", true,
		)
		return lockedPayment, nil
	}

	// 同一交易号已有实收记录（跨笔/跨单冻结）时不重复落库，仅冻结标记。
	if existing != nil {
		// 既有行与新证据金额或币种不一致时，把差异金额与脱敏来源留在既有行上，
		// 保留"渠道对同一流水给了两种事实"的可核对痕迹（缺陷 N10）；原金额、
		// 币种与处置一律不改写。
		if !existing.Amount.Decimal.Equal(amount) || !strings.EqualFold(existing.Currency, currency) {
			if err := rechargeStore.RecordReceiptAmountConflict(existing.ID,
				money.FromDecimal(amount), amountConflictEvidence(evidence, now), now); err != nil {
				return nil, err
			}
		}
		logger.Errorw("gpt_recharge_receipt_exception",
			"order_no", parent.OrderNo,
			"task_id", task.ID,
			"receipt_id", existing.ID,
			"trade_no", strings.TrimSpace(evidence.TradeNo),
			"exception_code", exceptionCode,
			"duplicate_trade", true,
		)
		return lockedPayment, nil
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
		AuditReason:     receiptAuditReason(evidence),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := rechargeStore.CreateReceipt(receipt); err != nil {
		return nil, err
	}
	logger.Errorw("gpt_recharge_receipt_exception",
		"order_no", parent.OrderNo,
		"task_id", task.ID,
		"receipt_id", receipt.ID,
		"trade_no", strings.TrimSpace(evidence.TradeNo),
		"exception_code", exceptionCode,
	)
	return lockedPayment, nil
}

// recordReceiptAmountConflict 处理"同一交易号的既有异常/重复款行又收到另一种金额"：
// 主款实收完好、任务已按主款履约，这类波动只说明异常流水自身事实不稳定，不足以
// 证明主款有风险。差异金额与脱敏来源单独留痕，任务不冻结、原行不改写（缺陷 N10）。
// 金额与币种完全一致时是纯重复通知，幂等返回。
func (s *Service) recordReceiptAmountConflict(
	rechargeStore gptcontract.Store,
	lockedPayment *paymentdomain.Payment,
	parent *orderdomain.Order,
	evidence paymentcontract.EpayEvidence,
	amount decimal.Decimal,
	currency string,
	existing *gptdomain.Receipt,
) (*paymentdomain.Payment, error) {
	if existing.Amount.Decimal.Equal(amount) && strings.EqualFold(existing.Currency, currency) {
		return lockedPayment, nil
	}
	now := time.Now().UTC()
	evidenceRef := amountConflictEvidence(evidence, now)
	if err := rechargeStore.RecordReceiptAmountConflict(existing.ID,
		money.FromDecimal(amount), evidenceRef, now); err != nil {
		return nil, err
	}
	logger.Errorw("gpt_recharge_receipt_amount_conflict",
		"order_no", parent.OrderNo,
		"receipt_id", existing.ID,
		"disposition", existing.Disposition,
		"trade_no", strings.TrimSpace(evidence.TradeNo),
		"booked_amount", existing.Amount.String(),
		"observed_amount", amount.String(),
		"observed_currency", currency,
		"evidence", evidenceRef,
	)
	return lockedPayment, nil
}

// amountConflictEvidence 只保留渠道、证明类型与观测时刻，不写付款人联系方式或 IP。
// receiptEvidenceConflictMarked 判断待核行是否已带持久冲突标记：标记在 audit_reason 的
// 因果链里（原待核原因 -> evidence_conflict），只要出现过一次矛盾证据，这条流水就不再
// 允许由任何单侧证据自动裁决。
func receiptEvidenceConflictMarked(receipt *gptdomain.Receipt) bool {
	if receipt == nil {
		return false
	}
	return strings.Contains(receipt.AuditReason, gptdomain.ReceiptAuditReasonEvidenceConflict)
}

// conflictAuditReason 把"证据冲突"接在原有待核原因后面，保留完整因果链（复审 R01-O1 的
// 同一口径）：事后复核要能看到这条行先是因什么进待核、后来又被什么判成冲突。
func conflictAuditReason(pendingReason string) string {
	pending := strings.TrimSpace(pendingReason)
	switch {
	case pending == "":
		return gptdomain.ReceiptAuditReasonEvidenceConflict
	case strings.Contains(pending, gptdomain.ReceiptAuditReasonEvidenceConflict):
		return pending
	default:
		return pending + " -> " + gptdomain.ReceiptAuditReasonEvidenceConflict
	}
}

// receiptConflictEvidenceRef 记录"是哪一次证据在什么时候对不上"：来源 / 证据等级 /
// 网关单号 / 时间。脱敏口径与其它留痕一致——不写付款人联系方式，也不写上游自由文本。
func receiptConflictEvidenceRef(evidence paymentcontract.EpayEvidence, at time.Time) string {
	return fmt.Sprintf("%s/%s/gw:%s/%s",
		strings.TrimSpace(evidence.Source), strings.TrimSpace(evidence.ProofKind),
		strings.TrimSpace(evidence.GatewayOrderNo), at.Format(time.RFC3339))
}

func amountConflictEvidence(evidence paymentcontract.EpayEvidence, at time.Time) string {
	return fmt.Sprintf("%s/%s/%s",
		strings.TrimSpace(evidence.Source), strings.TrimSpace(evidence.ProofKind), at.Format(time.RFC3339))
}

// receiptAuditReason 只返回审计原因标签；证据未携带付款人 IP 时记录缺 IP 原因，
// 不在库内写入 IP 明文。缺 IP 不阻断履约，也不作为可履约证明。
func receiptAuditReason(evidence paymentcontract.EpayEvidence) string {
	if strings.TrimSpace(evidence.PayerIP) == "" {
		return paymentcontract.EpayAuditIPEvidenceAbsent
	}
	return ""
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
