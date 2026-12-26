package application

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/crypto"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

var (
	// ErrAccessDenied 表示当前访问主体不持有该充值单的有效访问权。
	ErrAccessDenied = errors.New("recharge access denied")
	// ErrRecoveryInvalid 表示找回凭据无效、已消费、已过期、跨租户或订单不可转移。
	ErrRecoveryInvalid = errors.New("recharge recovery invalid")
)

// recoveryCodeTTL 是一次性找回码有效期；过期即拒，不可续用。
const recoveryCodeTTL = 30 * time.Minute

// Options 是充值访问与找回服务的构造参数。
type Options struct {
	Store  gptcontract.Store
	Reader gptcontract.OrderSnapshotReader
	// IndexSecret 联系索引 HMAC 密钥；RecoverySecret 找回码摘要 HMAC 密钥。
	// 二者必须相互独立；Secret 为单密钥遗留兼容入口。
	AESSecret      string
	IndexSecret    string
	RecoverySecret string
	Secret         string
	Now            func() time.Time
}

// Service 编排匿名访问校验、找回码签发与单笔订单权限转移。
type Service struct {
	store    gptcontract.Store
	reader   gptcontract.OrderSnapshotReader
	now      func() time.Time
	aesKey   []byte
	indexKey []byte
	codeKey  []byte
}

// NewService 构造访问与找回服务；IndexSecret 派生联系索引摘要密钥，
// RecoverySecret 派生找回码摘要密钥；两者必须独立。
func NewService(opts Options) *Service {
	requireNonNil(opts.Store, "store")
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	aesSecret := strings.TrimSpace(firstNonEmpty(opts.AESSecret, opts.Secret))
	indexSecret := strings.TrimSpace(firstNonEmpty(opts.IndexSecret, opts.Secret))
	recoverySecret := strings.TrimSpace(firstNonEmpty(opts.RecoverySecret, opts.Secret))
	indexSum := sha256.Sum256([]byte(indexSecret + "|contact-index"))
	codeSum := sha256.Sum256([]byte(recoverySecret + "|recovery-code"))
	return &Service{
		store:    opts.Store,
		reader:   opts.Reader,
		now:      now,
		aesKey:   crypto.DeriveKey(aesSecret),
		indexKey: indexSum[:],
		codeKey:  codeSum[:],
	}
}

// NewBrowserCredential 生成 256 位服务端浏览器随机量；raw 仅写入安全 Cookie，
// digest 为落库摘要，明文随机量不落库、不进日志、不进响应体（缺陷 35）。
func NewBrowserCredential(tenantID string) (raw string, digest string, err error) {
	buf := make([]byte, 32) // 256 位
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = hex.EncodeToString(buf)
	return raw, gptcontract.DeriveBrowserDigest(tenantID, raw), nil
}

// ContactNormalize 归一化联系方式，用于索引与比对。
func ContactNormalize(contact string) string {
	return strings.ToLower(strings.TrimSpace(contact))
}

// IssueRecoveryCode 为当前持有有效访问权的已付订单生成一次性找回码（≥128 位）。
// 明文仅本次返回，库中只存摘要；响应丢失时持有权设备可重新签发并作废旧码。
func (s *Service) IssueRecoveryCode(orderID uint, actor gptcontract.Actor) (string, error) {
	if orderID == 0 || actor.BrowserDigest == "" || actor.TenantID == "" {
		return "", ErrAccessDenied
	}
	task, err := s.store.GetTaskByParentOrderID(orderID)
	if err != nil {
		return "", ErrAccessDenied
	}
	if task == nil || !sameAccess(task, actor) {
		return "", ErrAccessDenied
	}
	if !recoveryIssuable(task) || task.FrozenReason != "" {
		return "", ErrAccessDenied
	}

	code, err := newRecoveryCode()
	if err != nil {
		return "", err
	}
	now := s.now()
	if err := s.store.IssueRecoveryDigest(task.ID, task.AccessVersion, s.digestCode(code), now.Add(recoveryCodeTTL), now); err != nil {
		return "", ErrAccessDenied
	}
	return code, nil
}

// Recover 凭联系方式与一次性找回码把单笔订单访问权转移到目标浏览器。
// 目标浏览器必须已保存与原浏览器不同的 Cookie；事务内消费旧码并提升访问版本。
func (s *Service) Recover(contact, code string, target gptcontract.Actor) (uint, error) {
	result, err := s.RecoverBound(contact, code, target)
	return result.OrderID, err
}

// RecoverBound 同 Recover，额外返回提升后的访问版本；版本只用于回执与审计，
// 传输层不再据此改写 Cookie（缺陷 35）。
func (s *Service) RecoverBound(contact, code string, target gptcontract.Actor) (gptcontract.RecoveryResult, error) {
	failed := gptcontract.RecoveryResult{}
	contact = ContactNormalize(contact)
	code = strings.TrimSpace(code)
	if contact == "" || code == "" || target.TenantID == "" || target.BrowserDigest == "" {
		return failed, ErrRecoveryInvalid
	}

	index := s.contactIndex(contact)
	candidates, err := s.store.ListTasksByContactIndex(target.TenantID, index)
	if err != nil {
		return failed, ErrRecoveryInvalid
	}
	codeDigest := s.digestCode(code)
	now := s.now()

	// bound：本设备**已经**绑定到该单（cookie 指纹相同）。转移早已成功、只是上次响应
	// 丢了（网络中断 / 页面被关）时，一次性找回码已被消费，买家再提交只会 403——钱付了、
	// 单在，却拿不到单号（缺陷 N17）。这类请求不需要再转移：访问权本来就在本设备手里，
	// 这里只把公开单号回给它；码仍然要求匹配，用于跨设备场景的 matched 分支一行未放宽。
	var matched, bound *gptdomain.Task
	for _, task := range candidates {
		if task == nil || task.TenantID != target.TenantID {
			continue
		}
		if !transferable(task) || task.FrozenReason != "" {
			continue
		}
		if task.BrowserDigest == target.BrowserDigest {
			// 已绑定本设备：只有在"这串码确实把这单交给了本设备"时才算幂等回执。
			// 转移成功后摘要被改写成 consumed:<codeDigest>，据此精确命中原单；
			// 同联系方式名下可能有多笔单，绝不能取"最近更新的一单"来猜——那会把买家
			// 带到自己没有在找的那一单（第三轮复核 R04 / 缺陷 N17 残留）。
			stored := ""
			if task.RecoveryDigest != nil {
				stored = *task.RecoveryDigest
			}
			if gptdomain.MatchesConsumedRecoveryDigest(stored, codeDigest) {
				if bound == nil || task.UpdatedAt.After(bound.UpdatedAt) {
					bound = task
				}
			}
			continue
		}
		if task.RecoveryDigest == nil || !hmacEqual(*task.RecoveryDigest, codeDigest) {
			continue
		}
		if task.RecoveryExpiresAt != nil && !task.RecoveryExpiresAt.After(now) {
			continue
		}
		matched = task
		break
	}
	if matched == nil {
		if bound == nil {
			return failed, ErrRecoveryInvalid
		}
		// 幂等恢复：不推进访问版本、不消费任何码，只回执该单的公开标识。
		if bound.ParentOrderID == nil {
			return failed, ErrRecoveryInvalid
		}
		return gptcontract.RecoveryResult{
			OrderID:       *bound.ParentOrderID,
			AccessVersion: bound.AccessVersion,
		}, nil
	}

	// 摘要与版本都交给存储层在事务内复核：只在候选行上比对摘要，读与写之间重发过码
	// 就会消费已作废的旧码（缺陷 07）。
	ok, err := s.store.TransferOnRecovery(matched.ID, matched.AccessVersion, codeDigest, target.BrowserDigest, now)
	if err != nil {
		return failed, ErrRecoveryInvalid
	}
	if !ok {
		// 并发竞争、版本 / 状态 / 冻结 / 有效期复核失败：统一返回无效，不泄露订单是否存在。
		return failed, ErrRecoveryInvalid
	}
	if matched.ParentOrderID == nil {
		return failed, ErrRecoveryInvalid
	}
	return gptcontract.RecoveryResult{
		OrderID:       *matched.ParentOrderID,
		AccessVersion: matched.AccessVersion + 1,
	}, nil
}

// ReadOrder 校验访问权后返回订单安全摘要；未验证访问权不返回任何详情。
func (s *Service) ReadOrder(orderID uint, actor gptcontract.Actor) (gptcontract.SafeSummary, error) {
	summary := gptcontract.SafeSummary{}
	if orderID == 0 || actor.BrowserDigest == "" || actor.TenantID == "" {
		return summary, ErrAccessDenied
	}
	task, err := s.store.GetTaskByParentOrderID(orderID)
	if err != nil {
		return summary, ErrAccessDenied
	}
	if task == nil || !sameAccess(task, actor) {
		return summary, ErrAccessDenied
	}
	if s.reader == nil {
		return summary, ErrAccessDenied
	}
	snapshot, err := s.reader.GetRechargeOrderSnapshot(orderID)
	if err != nil {
		return summary, ErrAccessDenied
	}
	if snapshot.BizType != constants.FulfillmentTypeGPTRecharge {
		return summary, ErrAccessDenied
	}
	summary.OrderNo = snapshot.OrderNo
	summary.SKUCode = snapshot.SKUCode
	summary.Amount = snapshot.Amount
	summary.Currency = snapshot.Currency
	summary.PaymentStatus = buyerPaymentStatus(snapshot.Status)
	summary.Stage = buyerStage(task.Status, task.FrozenReason != "", summary.PaymentStatus)
	summary.ExpiresAt = snapshot.ExpiresAt
	summary.ContactMasked = s.maskedContact(task)
	summary.TargetMasked = maskedLabel(task.TargetAccountID)
	summary.AllowedActions = allowedActions(task.Status, task.FrozenReason, summary.PaymentStatus)
	return summary, nil
}

// 买家可读阶段键（与前端 i18n `gptRecharge.stage.*` 一一对应）。服务端是唯一聚合点：
// 前端只按白名单归一，不再自行翻译父单状态，避免父单 paid/fulfilled 落进任务词表后
// 被显示成"状态未知"（缺陷 25）。
const (
	buyerStagePendingPayment = "pending_payment"
	buyerStageAwaitingAuth   = "awaiting_auth"
	buyerStageQueued         = "queued"
	buyerStageSubmitting     = "submitting"
	buyerStageProcessing     = "processing"
	buyerStageManualReview   = "manual_review"
	buyerStageRefundPending  = "refund_pending"
	buyerStageSuccess        = "success"
	buyerStageClosed         = "closed"
	buyerStageRefunded       = "refunded"
	buyerStageUnknown        = "unknown"
)

// 买家可读支付态；与阶段正交，退款一经确认即独立可见。
const (
	buyerPaymentUnpaid   = "unpaid"
	buyerPaymentPaid     = "paid"
	buyerPaymentRefunded = "refunded"
	buyerPaymentCanceled = "canceled"
	buyerPaymentUnknown  = "unknown"
)

// buyerPaymentStatus 把父单状态归一为买家支付态。父单状态是支付侧事实，未知取值一律
// unknown（fail-closed），绝不猜测成已付款。
func buyerPaymentStatus(orderStatus string) string {
	switch orderStatus {
	case constants.OrderStatusPendingPayment:
		return buyerPaymentUnpaid
	case constants.OrderStatusPaid,
		constants.OrderStatusFulfilling,
		constants.OrderStatusPartiallyDelivered,
		constants.OrderStatusPartiallyRefunded,
		constants.OrderStatusDelivered,
		constants.OrderStatusCompleted:
		return buyerPaymentPaid
	case constants.OrderStatusRefunded:
		return buyerPaymentRefunded
	case constants.OrderStatusCanceled:
		return buyerPaymentCanceled
	default:
		return buyerPaymentUnknown
	}
}

// buyerStage 把任务态 + 支付态聚合成买家可读阶段。优先级：
//  1. 支付已退款 → refunded（钱已退回，比"已关闭"更贴近事实）；
//  2. 任务终态 succeeded / closed；
//  3. 冻结（frozen_reason 非空，即转人工核查）→ manual_review，避免"排队中"骗人；
//  4. 其余按任务态映射；已付款但仍停在 pending_payment 的任务按待授权展示。
//
// 未知任务态一律 unknown，绝不落到 success。
func buyerStage(status gptdomain.Status, frozen bool, paymentStatus string) string {
	if paymentStatus == buyerPaymentRefunded {
		return buyerStageRefunded
	}
	switch status {
	case gptdomain.StatusSucceeded:
		return buyerStageSuccess
	case gptdomain.StatusClosed:
		return buyerStageClosed
	}
	if frozen {
		return buyerStageManualReview
	}
	switch status {
	case gptdomain.StatusPendingPayment:
		if paymentStatus == buyerPaymentPaid {
			return buyerStageAwaitingAuth
		}
		return buyerStagePendingPayment
	case gptdomain.StatusAwaitingAuth:
		return buyerStageAwaitingAuth
	case gptdomain.StatusQueued:
		return buyerStageQueued
	case gptdomain.StatusSubmitting:
		return buyerStageSubmitting
	case gptdomain.StatusProcessing, gptdomain.StatusVerification:
		return buyerStageProcessing
	case gptdomain.StatusManualReview:
		return buyerStageManualReview
	case gptdomain.StatusRefundPending:
		return buyerStageRefundPending
	default:
		return buyerStageUnknown
	}
}

// maskedContact 解密联系方式后返回脱敏串；密文为空、密钥缺失或解密失败一律回空串，
// 不向前端泄露解密失败原因。
func (s *Service) maskedContact(task *gptdomain.Task) string {
	if task.ContactCiphertext == "" || len(s.aesKey) == 0 {
		return ""
	}
	plain, err := crypto.Decrypt(s.aesKey, task.ContactCiphertext)
	if err != nil {
		return ""
	}
	return maskEmail(plain)
}

// maskEmail 邮箱掩码：保留首字符与域名；非邮箱串返回首字符加掩码。
func maskEmail(plain string) string {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return ""
	}
	if parts := strings.SplitN(plain, "@", 2); len(parts) == 2 {
		prefix := parts[0]
		if len(prefix) > 1 {
			prefix = prefix[:1]
		}
		return prefix + "***@" + parts[1]
	}
	if len(plain) > 1 {
		return plain[:1] + "***"
	}
	return "***"
}

// maskedLabel 目标账号掩码展示串：优先邮箱掩码，否则账号 ID 掩码；空值回空串。
func maskedLabel(accountID *string) string {
	if accountID == nil || strings.TrimSpace(*accountID) == "" {
		return ""
	}
	return maskEmail(*accountID)
}

// sameAccess 只比对站点与浏览器摘要：访问版本是单笔任务的内部状态（转移时递增，
// 用于找回码签发 / 转移的 CAS），不是浏览器身份的一部分。缺陷 35：全站只有一个
// Cookie，若把版本也拿来鉴权，找回一笔订单后其它订单（版本仍为 0）会被合法设备
// 自己挡住；浏览器可任意回带版本，版本比对也从来不是安全边界。
func sameAccess(task *gptdomain.Task, actor gptcontract.Actor) bool {
	// 只比站点 + 浏览器摘要：摘要由服务端按站点从 Cookie 原值派生，浏览器无法自报；
	// 访问版本是单笔任务内部的 CAS 状态，一个站点级 Cookie 装不下多笔订单各自的版本，
	// 把它当请求侧身份会让"找回 A 单就把 B 单挡在门外"（缺陷 35）。
	//
	// 两侧都必须非空：任一为空都视为无法确认归属，直接拒绝而不是"空 == 空"。
	if task.TenantID == "" || actor.TenantID == "" {
		return false
	}
	if task.BrowserDigest == "" || actor.BrowserDigest == "" {
		return false
	}
	return task.TenantID == actor.TenantID && task.BrowserDigest == actor.BrowserDigest
}

// transferable 已付且未履约终态的订单才允许转移访问权。
// 付款前签发的找回码在付款前不可用：转移访问权等于把"这笔未付单归谁"改写，
// 只有订单真正付款后才允许（设计：付款前可保存码、付款后方可转移）。
func transferable(task *gptdomain.Task) bool {
	switch task.Status {
	case gptdomain.StatusPendingPayment, gptdomain.StatusClosed, gptdomain.StatusSucceeded:
		return false
	default:
		return true
	}
}

// recoveryIssuable 允许签发找回码的任务状态：未关单、未履约终态即可。
// 与 transferable 分开是为了让买家在付款前就能保存一次性码（丢浏览器后仍能找回并付款），
// 而"码能不能用来换绑浏览器"仍由 transferable 在转移时把关（缺陷 24）。
func recoveryIssuable(task *gptdomain.Task) bool {
	switch task.Status {
	case gptdomain.StatusClosed, gptdomain.StatusSucceeded:
		return false
	default:
		return true
	}
}

// allowedActions 按任务状态派生前端可用能力词表；冻结单不提供任何动作。
// 词表与前端按钮门控一一对应：待付可发起支付 / 保存找回码 / 查单；等待授权可找回码、
// 预览授权、确认授权、安全换号、补交会话、销毁凭据与查单；会话过期类人工复核单仅可补交；
// 其余在途 / 人工 / 退款中状态仅可查单；终态为空。
func allowedActions(status gptdomain.Status, frozenReason string, paymentStatus string) []string {
	if frozenReason != "" {
		// 会话过期类人工复核单允许补交恢复；结局不明、卡不可用、业务拒绝、协议错误、
		// 证据冲突、错卡、歧义等其它冻结一律不给动作，禁止把冻结单重新推出。
		if status == gptdomain.StatusManualReview && gptdomain.IsSessionExpiredReason(frozenReason) {
			return []string{"attach_session"}
		}
		return []string{}
	}
	switch status {
	case gptdomain.StatusPendingPayment:
		// 已付款但任务尚未推进（webhook 已落账、worker 未推进）时不得再暴露"去支付"：
		// 按钮必须与真实可用动作一致（缺陷 25 验收"展示与允许操作一致"）。
		if paymentStatus == buyerPaymentPaid {
			return []string{"issue_recovery_code", "recheck"}
		}
		return []string{"pay", "issue_recovery_code", "recheck"}
	case gptdomain.StatusAwaitingAuth:
		return []string{"issue_recovery_code", "preview_grant", "confirm_grant", "change_account", "recheck", "attach_session", "destroy_session"}
	case gptdomain.StatusQueued, gptdomain.StatusSubmitting, gptdomain.StatusProcessing,
		gptdomain.StatusVerification, gptdomain.StatusManualReview, gptdomain.StatusRefundPending:
		return []string{"recheck"}
	default:
		return []string{}
	}
}

// newRecoveryCode 生成 128 位随机找回码，hex 编码为 32 位。
func newRecoveryCode() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Service) digestCode(code string) string {
	mac := hmac.New(sha256.New, s.codeKey)
	mac.Write([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) contactIndex(contact string) string {
	mac := hmac.New(sha256.New, s.indexKey)
	mac.Write([]byte(contact))
	return hex.EncodeToString(mac.Sum(nil))
}

func hmacEqual(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// utcNow 每次调用都重新取当前 UTC 时间。`time.Now().UTC` 是**方法值**，绑定在求值时
// 的那一刻：把它当默认时钟注入，会让长时间运行的进程一直用"构造瞬间"的时间。
func utcNow() time.Time { return time.Now().UTC() }
