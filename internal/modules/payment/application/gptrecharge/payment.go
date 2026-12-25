package gptrecharge

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/dujiao-next/internal/shared/serial"

	"github.com/shopspring/decimal"
)

var (
	ErrRechargeDisabled = errors.New("gpt recharge payment disabled")
	ErrRechargeInvalid  = errors.New("gpt recharge order invalid")
	ErrRechargeChannel  = errors.New("gpt recharge channel not allowed")
	// ErrRechargeAccessVersion 表示"发起支付的浏览器不是该单的持有人"。
	// 名字沿用历史（旧实现比的是访问版本），判定已改为站点 + 浏览器摘要（缺陷 35）：
	// 版本只随任务转移自增，不参与任何鉴权。
	ErrRechargeAccessVersion    = errors.New("gpt recharge access version mismatch")
	ErrRechargeTxAdapterMissing = errors.New("gpt recharge transaction adapter missing")
	ErrRechargeAttemptConflict  = errors.New("gpt recharge attempt conflict")
)

// Config 充值收款配置快照，由装配层从全局配置注入。
type Config struct {
	Enabled         bool
	ProductID       string
	EpayChannelID   uint
	EpayVersion     string
	MerchantBaseURL string
	KeySource       string
}

// Creator 是既有网关创建路径的窄端口；实现由装配层接入，应用层不感知具体适配器。
// 入参必须带原尝试标识与原网关单号：建单与回写都只能落在这一条尝试上（缺陷 03）。
type Creator interface {
	CreateRechargePayment(ctx context.Context, input paymentcontract.RechargeCreateInput) (paymentcontract.PaymentStart, error)
}

// Options 构造充值收款服务所需的全部窄端口。
type Options struct {
	Config       Config
	PaymentStore paymentcontract.Store
	ChannelStore paymentcontract.ChannelStore
	Creator      Creator
	Verifier     paymentcontract.EpayRechargeVerifier
}

// Service 订阅充值的支付尝试编排：复用待决/已付尝试，固定易支付支付宝渠道，
// 建单结果不明时先按持久化单号查证，不生成第二条链接。
type Service struct {
	cfg          Config
	paymentStore paymentcontract.Store
	channelStore paymentcontract.ChannelStore
	creator      Creator
	verifier     paymentcontract.EpayRechargeVerifier
}

// NewService 构造充值收款服务。
func NewService(opts Options) *Service {
	return &Service{
		cfg:          opts.Config,
		paymentStore: opts.PaymentStore,
		channelStore: opts.ChannelStore,
		creator:      opts.Creator,
		verifier:     opts.Verifier,
	}
}

// PaymentCreatorReady 报告建单器依赖是否已装配。装配层在开售时必须据此预检：
// 缺失即拒绝装配，避免运行期先落库 initiated 尝试、再在拿链接时才发现无法建单（缺陷 03）。
func (s *Service) PaymentCreatorReady() bool {
	return s != nil && s.creator != nil
}

// 包级生成器便于测试固定保留单号；生产走 serial.Generate("RGP")。
var newRechargeGatewayOrderNo = func() string { return serial.Generate("RGP") }

// StartRechargePayment 为指定充值父单发起（或复用）一笔支付尝试。
//
// 归属校验只认浏览器摘要（由服务端按站点派生后传入）：缺陷 35 指出这里曾拿
// 任务 CAS 版本（task.Version，提交代次）当访问版本比对，既拦不住越权，也会把
// 合法持单人挡在门外。
func (s *Service) StartRechargePayment(ctx context.Context, orderID uint, browserDigest []byte) (paymentcontract.PaymentStart, error) {
	if !s.cfg.Enabled {
		return paymentcontract.PaymentStart{}, ErrRechargeDisabled
	}
	if orderID == 0 {
		return paymentcontract.PaymentStart{}, ErrRechargeInvalid
	}
	if s.creator == nil {
		// 依赖预检前移：建单器缺失必须在落库 initiated 尝试之前拒绝，
		// 否则库里会留下一条永远拿不到链接的尝试，重试只能返回 processing（缺陷 03）。
		return paymentcontract.PaymentStart{}, ErrRechargeChannel
	}

	var attempt *paymentdomain.Payment
	var lockedOrder *orderdomain.Order
	reused := false

	err := s.paymentStore.WithinTransaction(func(tx paymentcontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		rechargeStore := rechargePort.Recharge()

		locked, err := tx.Orders().GetByIDForUpdate(orderID)
		if err != nil || locked == nil {
			return ErrRechargeInvalid
		}
		if locked.ParentID != nil {
			return ErrRechargeInvalid
		}
		if locked.BizType != constants.FulfillmentTypeGPTRecharge {
			return ErrRechargeInvalid
		}
		if locked.Status != constants.OrderStatusPendingPayment {
			return ErrRechargeInvalid
		}
		if locked.ExpiresAt != nil && !locked.ExpiresAt.After(time.Now()) {
			return ErrRechargeInvalid
		}
		clientIP := strings.TrimSpace(locked.ClientIP)
		if clientIP == "" {
			return ErrRechargeInvalid
		}
		if locked.Currency != constants.SiteCurrencyDefault {
			return ErrRechargeInvalid
		}

		children, err := tx.Orders().ListChildren(orderID)
		if err != nil || len(children) != 1 {
			return ErrRechargeInvalid
		}
		lockedChild, err := tx.Orders().GetByIDForUpdate(children[0].ID)
		if err != nil || lockedChild == nil {
			return ErrRechargeInvalid
		}
		if lockedChild.ParentID == nil || *lockedChild.ParentID != orderID {
			return ErrRechargeInvalid
		}
		if lockedChild.BizType != constants.FulfillmentTypeGPTRecharge {
			return ErrRechargeInvalid
		}

		task, err := rechargeStore.GetTaskByChildOrderID(lockedChild.ID)
		if err != nil || task == nil {
			return ErrRechargeInvalid
		}
		if task.ParentOrderID == nil || *task.ParentOrderID != orderID {
			return ErrRechargeInvalid
		}
		switch task.Status {
		case gptdomain.StatusPendingPayment, gptdomain.StatusAwaitingAuth, gptdomain.StatusQueued:
		default:
			return ErrRechargeInvalid
		}
		// 资金路径 fail-closed：没有摘要（传输层漏拦截）或摘要不符一律拒绝，
		// 绝不让零值摘要撞上库里摘要为空的脏数据而放行。
		actorDigest := strings.TrimSpace(string(browserDigest))
		if actorDigest == "" || task.BrowserDigest != actorDigest {
			return ErrRechargeAccessVersion
		}

		items, err := tx.Orders().ListItemsByOrderID(lockedChild.ID)
		if err != nil || len(items) != 1 {
			return ErrRechargeInvalid
		}
		skuCode, _ := items[0].SKUSnapshotJSON["sku_code"].(string)
		slot := gptcontract.PendingSlotDigest(task.TenantID, actorDigest, strings.ToUpper(strings.TrimSpace(skuCode)))
		if task.PendingSlot == nil || *task.PendingSlot != slot {
			return ErrRechargeInvalid
		}
		if s.cfg.ProductID != "" && strconv.FormatUint(uint64(items[0].ProductID), 10) != s.cfg.ProductID {
			return ErrRechargeInvalid
		}

		onlineAmount := locked.TotalAmount.Decimal.Sub(locked.WalletPaidAmount.Decimal)
		if onlineAmount.LessThanOrEqual(decimal.Zero) {
			return ErrRechargeInvalid
		}
		now := time.Now()

		// 核对全部未决尝试：只认有链接记录的查询会漏掉刚落库的 initiated 尝试，
		// 必须遍历订单上的全部支付记录。已付终态优先；待决尝试取最新一笔。
		payments, err := tx.Payments().ListByOrderID(orderID)
		if err != nil {
			return ErrRechargeInvalid
		}
		var pending []*paymentdomain.Payment
		for i := range payments {
			p := &payments[i]
			switch p.Status {
			case constants.PaymentStatusSuccess:
				attempt = p
				lockedOrder = locked
				reused = true
				return nil
			case constants.PaymentStatusInitiated, constants.PaymentStatusPending:
				// 已被替换或已过期的待决尝试不得复用：落入新建分支生成新链接。
				if p.SupersededAt != nil {
					continue
				}
				if p.ExpiredAt != nil && !p.ExpiredAt.After(now) {
					continue
				}
				pending = append(pending, p)
			}
		}
		if len(pending) > 0 {
			latest := pending[0]
			for _, p := range pending[1:] {
				if p.CreatedAt.After(latest.CreatedAt) || (p.CreatedAt.Equal(latest.CreatedAt) && p.ID > latest.ID) {
					latest = p
				}
			}
			channel, err := s.resolveChannel(tx, onlineAmount)
			if err != nil {
				return err
			}
			if err := validateBoundChannel(latest, channel); err != nil {
				return err
			}
			attempt = latest
			lockedOrder = locked
			reused = true
			return nil
		}

		channel, err := s.resolveChannel(tx, onlineAmount)
		if err != nil {
			return err
		}

		gatewayNo := newRechargeGatewayOrderNo()
		if len(gatewayNo) > 32 {
			return ErrRechargeInvalid
		}
		merchantID, _ := channel.ConfigJSON["merchant_id"].(string)
		channelVersion, _ := channel.ConfigJSON["epay_version"].(string)
		// 网关地址同样要快照：同一个商户与版本仍可能被改指到另一个网关，
		// 查单必须问"当初下发的那个网关"，否则问到的证据不属于本尝试（缺陷 N19）。
		gatewayURL, _ := channel.ConfigJSON["gateway_url"].(string)
		attempt = &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channel.ID,
			ProviderType:    channel.ProviderType,
			ChannelType:     channel.ChannelType,
			InteractionMode: channel.InteractionMode,
			Amount:          money.FromDecimal(onlineAmount.Round(2)),
			FeePolicy:       constants.PaymentFeePolicyNone,
			Currency:        constants.SiteCurrencyDefault,
			Status:          constants.PaymentStatusInitiated,
			GatewayOrderNo:  gatewayNo,
			CreatedAt:       now,
			UpdatedAt:       now,
			ProviderPayload: jsonmap.JSON{
				"merchant_id":  strings.TrimSpace(merchantID),
				"epay_version": strings.TrimSpace(channelVersion),
				"gateway_url":  strings.TrimSpace(gatewayURL),
				"biz_type":     constants.FulfillmentTypeGPTRecharge,
			},
		}
		attempt.PaymentAttemptKey = &gatewayNo
		if err := tx.Payments().Create(attempt); err != nil {
			return ErrRechargeAttemptConflict
		}
		lockedOrder = locked
		return nil
	})
	if err != nil {
		return paymentcontract.PaymentStart{}, err
	}

	if reused {
		// 复用未决尝试时不再重新外呼（缺陷 N19）：响应丢失的尝试可能在网关侧已经有单，
		// 再外呼一次就是第二个可支付入口。买家要靠"明确失败置失败 / 查证原尝试"两条
		// 通道脱困，而不是靠重复建单。只有仍可能成单（未终态且无链接）才标记处理中。
		return toPaymentStart(attempt, isUndecidedStatus(attempt.Status) &&
			strings.TrimSpace(attempt.PayURL) == "" && strings.TrimSpace(attempt.QRCode) == ""), nil
	}

	created, err := s.creator.CreateRechargePayment(ctx, paymentcontract.RechargeCreateInput{
		OrderID:        lockedOrder.ID,
		PaymentID:      attempt.ID,
		ChannelID:      attempt.ChannelID,
		GatewayOrderNo: attempt.GatewayOrderNo,
		ClientIP:       strings.TrimSpace(lockedOrder.ClientIP),
	})
	if err != nil {
		switch {
		case errors.Is(err, paymentcontract.ErrRechargeAttemptInvalid),
			errors.Is(err, paymentcontract.ErrRechargeChannelUnavailable):
			// 本地前置校验就没过：根本没外呼，属明确失败，直接上报，不再查单。
			return paymentcontract.PaymentStart{}, err
		case errors.Is(err, paymentcontract.ErrRechargeCreateRejected):
			// 网关明确没受理，尝试已被置失败：属明确失败，直接上报，买家重试会拿到新尝试。
			return paymentcontract.PaymentStart{}, err
		case errors.Is(err, paymentcontract.ErrRechargeAttemptSettled):
			// 外呼期间已被回调 / 钱包支付接管：以库里的终态为准，本次链接不回填。
			return s.settledStart(attempt.ID)
		default:
			// 建单结果不明：先按持久化单号查原网关，不生成第二条链接。
			return s.recoverAmbiguous(ctx, attempt)
		}
	}

	reloaded, err := s.paymentStore.GetByIDForUpdate(attempt.ID)
	if err != nil || reloaded == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeInvalid
	}
	// 再读一次库：外呼这段时间里回调可能已经把这笔款记账成功。返回值必须以
	// **持久化事实**为准——终态优先，既不把已成功的尝试退回 pending，也不把
	// 已经失效的链接再发给买家（缺陷 N19）。
	start := toPaymentStart(reloaded, isUndecidedStatus(reloaded.Status) &&
		strings.TrimSpace(reloaded.PayURL) == "" && strings.TrimSpace(reloaded.QRCode) == "")
	if isUndecidedStatus(reloaded.Status) {
		// 只有仍未终态时，才用本次外呼的结果补齐库里还缺的链接。
		if start.PayURL == "" {
			start.PayURL = strings.TrimSpace(created.PayURL)
		}
		if start.QRCode == "" {
			start.QRCode = strings.TrimSpace(created.QRCode)
		}
	}
	return start, nil
}

// isUndecidedStatus 尝试是否仍未终态（还能给出可支付入口的状态）。
func isUndecidedStatus(status string) bool {
	return status == constants.PaymentStatusInitiated || status == constants.PaymentStatusPending
}

// settledStart 在尝试已被别人接管时按库里的终态回执；读不到就保持处理中，
// 既不猜终态、也不生成第二个链接。
func (s *Service) settledStart(paymentID uint) (paymentcontract.PaymentStart, error) {
	latest, err := s.paymentStore.GetByID(paymentID)
	if err != nil || latest == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeInvalid
	}
	return toPaymentStart(latest, isUndecidedStatus(latest.Status) &&
		strings.TrimSpace(latest.PayURL) == "" && strings.TrimSpace(latest.QRCode) == ""), nil
}

// validateBoundChannel 核对既有尝试绑定的商户/版本/渠道与当前配置一致；
// 配置变化不改付、不切商户。
func validateBoundChannel(p *paymentdomain.Payment, channel *paymentdomain.PaymentChannel) error {
	// 渠道类型大小写口径与建单适配器一致（缺陷 N19 复审 O1）。
	if p.ChannelID != channel.ID ||
		!strings.EqualFold(p.ProviderType, channel.ProviderType) ||
		!strings.EqualFold(p.ChannelType, channel.ChannelType) {
		return ErrRechargeChannel
	}
	if p.PaymentAttemptKey == nil || *p.PaymentAttemptKey != p.GatewayOrderNo {
		return ErrRechargeChannel
	}
	snapshotMerchant, _ := p.ProviderPayload["merchant_id"].(string)
	currentMerchant, _ := channel.ConfigJSON["merchant_id"].(string)
	if snapshotMerchant == "" || snapshotMerchant != currentMerchant {
		return ErrRechargeChannel
	}
	snapshotVersion, _ := p.ProviderPayload["epay_version"].(string)
	currentVersion, _ := channel.ConfigJSON["epay_version"].(string)
	if snapshotVersion == "" || snapshotVersion != currentVersion {
		return ErrRechargeChannel
	}
	// 复用同样要绑定原网关：同商户同版本被改指到另一个网关后，这条链接已经不属于
	// 该尝试（缺陷 N19 复审 O1）。历史尝试没有网关快照时按既有口径不比对。
	currentGateway, _ := channel.ConfigJSON["gateway_url"].(string)
	if snapshotGateway := snapshotString(p, "gateway_url"); snapshotGateway != "" &&
		snapshotGateway != strings.TrimSpace(currentGateway) {
		return ErrRechargeChannel
	}
	return nil
}

// resolveChannel 在事务内读取并校验固定易支付支付宝渠道：启用、版本与配置一致、
// 商户号非空、禁币种换算、CNY 正额且在渠道限额内。
func (s *Service) resolveChannel(tx paymentcontract.Transaction, onlineAmount decimal.Decimal) (*paymentdomain.PaymentChannel, error) {
	if s.cfg.EpayChannelID == 0 {
		return nil, ErrRechargeChannel
	}
	channel, err := tx.PaymentChannels().GetByID(s.cfg.EpayChannelID)
	if err != nil || channel == nil || !channel.IsActive {
		return nil, ErrRechargeChannel
	}
	if strings.EqualFold(channel.ProviderType, constants.PaymentProviderWallet) {
		return nil, ErrRechargeChannel
	}
	if !strings.EqualFold(channel.ProviderType, constants.PaymentProviderEpay) {
		return nil, ErrRechargeChannel
	}
	if !strings.EqualFold(channel.ChannelType, constants.PaymentChannelTypeAlipay) {
		return nil, ErrRechargeChannel
	}

	channelVersion, _ := channel.ConfigJSON["epay_version"].(string)
	if strings.TrimSpace(channelVersion) != strings.TrimSpace(s.cfg.EpayVersion) {
		logger.Warnw("gpt_recharge channel version mismatch",
			"channel_id", channel.ID, "channel_version", channelVersion, "configured", s.cfg.EpayVersion)
		return nil, ErrRechargeChannel
	}
	merchantID, _ := channel.ConfigJSON["merchant_id"].(string)
	if strings.TrimSpace(merchantID) == "" {
		return nil, ErrRechargeChannel
	}
	// 网关地址缺失时建单必然发不出去；在这里提前失败，而不是等 create 适配器报错
	// （缺陷 N19 复审 O6）。
	if gatewayURL, _ := channel.ConfigJSON["gateway_url"].(string); strings.TrimSpace(gatewayURL) == "" {
		return nil, ErrRechargeChannel
	}
	// 充值尝试固定 FeePolicyNone（金额即上游应付），带手续费的渠道会让"收款额 ≠ 应付额"，
	// 在上游记账与退款口径上都对不上，因此明确拒绝而不是静默忽略（缺陷 03）。
	// 任何非零费率/固定费都拒绝：负值同样是配置错误，不能当"免费"放行。
	if !channel.FeeRate.Decimal.IsZero() || !channel.FixedFee.Decimal.IsZero() {
		logger.Warnw("gpt_recharge channel carries fee",
			"channel_id", channel.ID, "fee_rate", channel.FeeRate.String(), "fixed_fee", channel.FixedFee.String())
		return nil, ErrRechargeChannel
	}
	targetCurrency, _ := channel.ConfigJSON["target_currency"].(string)
	exchangeRate, _ := channel.ConfigJSON["exchange_rate"].(string)
	if strings.TrimSpace(targetCurrency) != "" || strings.TrimSpace(exchangeRate) != "" {
		logger.Warnw("gpt_recharge channel requires currency conversion", "channel_id", channel.ID)
		return nil, ErrRechargeChannel
	}
	if err := paymentapp.ValidatePaymentCurrencyForChannel(constants.SiteCurrencyDefault, channel); err != nil {
		return nil, ErrRechargeChannel
	}
	if err := paymentapp.ValidatePaymentAmountForChannel(onlineAmount.Round(2), channel); err != nil {
		return nil, ErrRechargeChannel
	}
	return channel, nil
}

// recoverAmbiguous 在外呼结果不明时按原单号查证；商户身份、金额币种与原尝试一致且
// 状态确认已付才走同一实收归属事务；否则保持处理中，不生成第二条链接。
func (s *Service) recoverAmbiguous(ctx context.Context, attempt *paymentdomain.Payment) (paymentcontract.PaymentStart, error) {
	if s.verifier == nil {
		return toPaymentStart(attempt, true), nil
	}
	raw, err := s.channelQueryConfig(attempt)
	if err != nil {
		// 拿不到原渠道的完整网关配置就无法在服务端确认这笔款，保持处理中并等回调。
		return toPaymentStart(attempt, true), nil
	}
	evidence, err := s.verifier.QueryRecharge(ctx, raw, attempt.GatewayOrderNo)
	if err != nil {
		return toPaymentStart(attempt, true), nil
	}
	merchant, _ := attempt.ProviderPayload["merchant_id"].(string)
	if evidence.MerchantID == "" || evidence.MerchantID != merchant {
		return toPaymentStart(attempt, true), nil
	}
	if evidence.GatewayOrderNo != attempt.GatewayOrderNo || evidence.Status != constants.EpayTradeStatusSuccess {
		return toPaymentStart(attempt, true), nil
	}
	// 金额比对同样走全站定点入口，指数 / 超长小数一律视为证据不成立。
	evidenceAmount, err := money.ParseFixed2(evidence.AmountRaw)
	if err != nil || !evidenceAmount.Decimal.Equal(attempt.Amount.Decimal) {
		return toPaymentStart(attempt, true), nil
	}
	if evidenceCurrency := strings.TrimSpace(evidence.Currency); evidenceCurrency != "" && !strings.EqualFold(evidenceCurrency, attempt.Currency) {
		return toPaymentStart(attempt, true), nil
	}

	// 查证已付：走与回调同一的实收归属事务，产生 attributed 收款行并推进任务；
	// 不得只把支付标 Success。归属失败保持处理中，交由补偿扫描 / 主动查单重试。
	if _, err := s.ApplyRechargeReceipt(ctx, evidence); err != nil {
		return toPaymentStart(attempt, true), nil
	}
	latest, err := s.paymentStore.GetByID(attempt.ID)
	if err != nil || latest == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeInvalid
	}
	return toPaymentStart(latest, false), nil
}

func toPaymentStart(p *paymentdomain.Payment, processing bool) paymentcontract.PaymentStart {
	return paymentcontract.PaymentStart{
		PaymentID:      p.ID,
		GatewayOrderNo: p.GatewayOrderNo,
		Status:         p.Status,
		PayURL:         p.PayURL,
		QRCode:         p.QRCode,
		Processing:     processing,
	}
}
