package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 上游订单状态原值，逐字对应 merchant-api.md「订单查询」状态表。
const (
	// MerchantStatusPending 排队中，继续查询。
	MerchantStatusPending = "pending"
	// MerchantStatusProcessing 处理中，继续查询。
	MerchantStatusProcessing = "processing"
	// MerchantStatusChecking 核验中，继续查询。
	MerchantStatusChecking = "checking"
	// MerchantStatusPendingVerification 订阅结果待核验：不能按成功或失败处理，禁止重复创建充值订单。
	MerchantStatusPendingVerification = "pending_verification"
	// MerchantStatusSuccess 订阅成功，停止轮询。
	MerchantStatusSuccess = "success"
	// MerchantStatusFailed 订单失败或取消，停止轮询该订单。
	MerchantStatusFailed = "failed"
)

// 接口协议版本白名单；不在集合内的版本按未知处置，补偿扫描 fail-closed 跳过外呼。
const (
	RechargeVersionV1 = "v1"
	RechargeVersionV2 = "v2"
)

// KnownRechargeVersion 判断版本是否在白名单内。
func KnownRechargeVersion(version string) bool {
	switch version {
	case RechargeVersionV1, RechargeVersionV2:
		return true
	}
	return false
}

// 商户端口错误。生产装配缺配置时返回 ErrMerchantNotConfigured，保持停卖，
// 绝不返回假成功；托管授权接口未获供应商契约前返回 ErrMerchantGrantNotConfigured。
var (
	ErrMerchantNotConfigured      = errors.New("recharge merchant not configured")
	ErrMerchantGrantNotConfigured = errors.New("recharge hosted grant endpoint not configured")
	ErrMerchantRejected           = errors.New("recharge merchant rejected request")
	ErrMerchantProtocol           = errors.New("recharge merchant protocol error")
)

// 上游失败的安全描述标签。只允许本文件定义的常量，绝不拼接上游原文。
const (
	// MerchantReasonInvalidJSON 响应体不是合法 JSON 信封。
	MerchantReasonInvalidJSON = "invalid_json"
	// MerchantReasonMissingCode 信封缺少 code 字段（缺字段不等于成功）。
	MerchantReasonMissingCode = "missing_code"
	// MerchantReasonEmptyData code=0 但 data 缺失或为 null。
	MerchantReasonEmptyData = "empty_data"
	// MerchantReasonNon2xx 非 2xx 状态码。
	MerchantReasonNon2xx = "non_2xx"
	// MerchantReasonRejected 上游返回非成功业务码。
	MerchantReasonRejected = "rejected"
)

// MerchantFailure 是上游失败的可安全外发描述：只含类别、白名单标签、数值业务码与
// 关联号，不携带上游 message 原文——原文可能回显卡密或目标邮箱（缺陷 28）。
type MerchantFailure struct {
	Kind        error  // ErrMerchantProtocol 或 ErrMerchantRejected
	Reason      string // 上面定义的 MerchantReason* 之一
	HTTPStatus  int    // HTTP 状态码；超时 / 无响应时为 0
	Code        int    // 上游业务码；未取得时为 0
	Correlation string // 上游关联号（已按字符白名单与长度约束）
}

// Error 只输出安全字段：类别、标签、数值码、关联号。
func (f *MerchantFailure) Error() string {
	if f == nil {
		return ErrMerchantProtocol.Error()
	}
	if f.Correlation != "" {
		return fmt.Sprintf("%s: %s code=%d correlation=%s", f.Kind.Error(), f.Reason, f.Code, f.Correlation)
	}
	return fmt.Sprintf("%s: %s code=%d", f.Kind.Error(), f.Reason, f.Code)
}

// Unwrap 让 errors.Is(err, ErrMerchantRejected/ErrMerchantProtocol) 继续成立。
func (f *MerchantFailure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Kind
}

// SafeErrorDetail 返回可写入事件、人工核查记录与告警的错误描述。上游商户失败只保留
// 类别、白名单标签、数值码与关联号；其它错误原样返回，由调用方自行截断。
func SafeErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	var failure *MerchantFailure
	if errors.As(err, &failure) {
		return failure.Error()
	}
	if errors.Is(err, ErrMerchantRejected) {
		return ErrMerchantRejected.Error()
	}
	if errors.Is(err, ErrMerchantProtocol) {
		return ErrMerchantProtocol.Error()
	}
	return err.Error()
}

// 上游自由文本的受控留存（缺陷 N18）。渠道回显的 order_type / status /
// failure_reason / verification_state 都可能是任意字符串，甚至直接回显敏感内容；
// 任务冻结原因、事件与告警只允许写受控码，原文一律不落地。原文与受控码之间
// 只保留不可逆指纹，用于把同类取值聚到一起。
const (
	// UpstreamTokenUnrecognized 未知枚举取值的受控占位（status / order_type / 核验子状态）。
	UpstreamTokenUnrecognized = "unrecognized"
	// UpstreamTokenUnspecified 上游没有给出该自由文本。
	UpstreamTokenUnspecified = "unspecified"
	// UpstreamTokenUnclassified 自由文本无法归入受控类别，只留指纹。
	UpstreamTokenUnclassified = "unclassified"
)

// upstreamStatusWhitelist 订单状态白名单，逐字对应 merchant-api.md 状态表。
var upstreamStatusWhitelist = []string{
	MerchantStatusPending,
	MerchantStatusProcessing,
	MerchantStatusChecking,
	MerchantStatusPendingVerification,
	MerchantStatusSuccess,
	MerchantStatusFailed,
}

// UpstreamStatusToken 把上游状态收敛成受控码：白名单内返回规范化取值，
// 其余一律 UpstreamTokenUnrecognized。绝不返回上游原文。
func UpstreamStatusToken(status string) string {
	return UpstreamEnumToken(status, upstreamStatusWhitelist, UpstreamTokenUnrecognized)
}

// UpstreamEnumToken 把上游枚举取值收敛成受控码：命中 allowed（忽略大小写与
// 首尾空白）返回规范化取值，否则返回 placeholder。绝不返回上游原文。
func UpstreamEnumToken(value string, allowed []string, placeholder string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return placeholder
	}
	for _, candidate := range allowed {
		if normalized == strings.ToLower(strings.TrimSpace(candidate)) {
			return normalized
		}
	}
	return placeholder
}

// UpstreamFailureReasonToken 把上游失败原因收敛成受控码：空值返回
// UpstreamTokenUnspecified，其余返回 "unclassified:<12 位指纹>"。指纹是
// SHA-256 摘要前缀，不可逆、无法反查原文，只用于把同类失败聚到一起；
// 失败原因常带卡号、目标账号或渠道内部信息，原文绝不落地。
func UpstreamFailureReasonToken(reason string) string {
	fingerprint := EvidenceFingerprint(reason)
	if fingerprint == "" {
		return UpstreamTokenUnspecified
	}
	return UpstreamTokenUnclassified + ":" + fingerprint[:12]
}

// 授权核验分类错误，便于排障与分流。
var (
	ErrGrantInvalid        = errors.New("recharge grant invalid")
	ErrGrantExpired        = errors.New("recharge grant expired")
	ErrGrantTargetMismatch = errors.New("recharge grant target mismatch")
	ErrGrantUncomparable   = errors.New("recharge grant target uncomparable")
)

// Merchant 是上游充值商户的履约端口。适配器位于 infrastructure/merchant，
// 应用层不感知具体 HTTP 线协议。
type Merchant interface {
	// VerifyGrant 按受限授权引用核验上游授权（签发方、受众、目标、一次性挑战与有效期）。
	// 上游契约尚未提供托管授权接口；生产实现必须返回 ErrMerchantGrantNotConfigured。
	VerifyGrant(ctx context.Context, ref string) (Grant, error)
	// Create 以 card_key 模式向上游创建充值订单；仅受理成功返回 Accepted。
	Create(ctx context.Context, input CreateInput) (Accepted, error)
	// Query 按上游 UUID 批量查询；未匹配项跳过，按 UUID 映射，缺项 / 重复 / 未知项独立处理，不串单。
	Query(ctx context.Context, ids []string) ([]Result, error)
}

// AuthCapability 声明上游是否已提供受托授权契约（VerifyGrant 能真实核验授权材料）。
// 未提供时禁止开售：收款通道健康但无法把买家的账号授权交给上游，等于"收款后无法充值"，
// 风险由买家承担（缺陷 02）。销售闸门据此停售，与提交开关相互独立。
type AuthCapability interface {
	AuthorizationContractReady() bool
}

// Challenge 是服务端签发的一次性授权挑战：绑定订单、访问版本、提交代次与到期时间。
// 明文挑战 ID 仅本次返回，库中只存摘要；确认时锁内重验，消费后不可复用。
type Challenge struct {
	ID            string    `json:"challenge_id"`
	OrderID       uint      `json:"order_id"`
	AccessVersion uint64    `json:"access_version"`
	AttemptNo     int       `json:"attempt_no"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// MaskedTarget 是授权目标的脱敏视图；Digest 为服务端比对用的目标摘要，
// 不回传完整登录凭据，序列化时永不外泄。
type MaskedTarget struct {
	Email     string `json:"email_masked"`
	AccountID string `json:"account_masked"`
	Digest    string `json:"-"`
}

// Grant 是上游受限授权引用的核验结果。真实授权线协议未确认前不绑定猜测字段。
type Grant struct {
	Ref         string
	Target      MaskedTarget
	IssuedAt    time.Time
	ExpiresAt   time.Time
	ChallengeID string
}

// Valid 校验授权在 now 仍有效，且目标摘要与期望一致；空引用、过期、目标不符分别返回分类错误。
// expectedDigest 为空时只校验授权自身完整性。
func (g Grant) Valid(now time.Time, expectedDigest string) error {
	if g.Ref == "" || g.Target.Digest == "" {
		return ErrGrantInvalid
	}
	if !g.ExpiresAt.After(now) {
		return ErrGrantExpired
	}
	if expectedDigest != "" && g.Target.Digest != expectedDigest {
		return ErrGrantTargetMismatch
	}
	return nil
}

// CreateInput 创建上游充值订单输入。首发仅 card_key 模式，
// 不含地区、planType、银行卡等直充字段。
// AccessToken / SessionToken 为会话路径凭据明文，只在提交上游调用栈内存在：
// 不进日志、错误串、事件与持久化存储；legacy 授权路径留空。
type CreateInput struct {
	MerchantID     string
	IdempotencyKey string
	CardKey        string
	Email          string
	AccountID      string
	AccessToken    string
	SessionToken   string
}

// Accepted 是上游受理回执；受理只代表已建单，最终结果以查询为准。
type Accepted struct {
	UpstreamUUID string
	CardKey      string
	OrderType    string
	PlanType     string
	Email        string
}

// Attribution 是受理时固化的不可逆归属快照：上游订单号之外的归属证明。
// 只保存类型与指纹，不含卡号 / 邮箱明文；核销时逐项复核（缺陷 15）。
type Attribution struct {
	OrderType   string
	PlanType    string
	CardDigest  string
	EmailDigest string
	AttemptNo   int
}

// EvidenceFingerprint 计算归属指纹：SHA-256 摘要，不可逆、不可反查，用于
// 证明"核销结果与受理事实是同一张卡、同一个目标"。空值返回空串（视为缺失）。
func EvidenceFingerprint(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// Result 是上游订单查询结果；未匹配项不出现在结果切片中。
type Result struct {
	UpstreamUUID      string
	OrderType         string
	CardKey           string
	Email             string
	PlanType          string
	Status            string
	PaymentConfirmed  bool
	VerificationState string
	FailureReason     string
	RetryBatchNo      string
	RetryAttempt      int
}

// QueryExpectation 是一次批量查询的请求侧事实：只有本批实际请求过的
// (UUID, 任务, 乐观版本, 代次, 商户) 才允许被查询结果推进（缺陷 21）。
// 响应不得自行决定"这条结果属于哪张单"。
type QueryExpectation struct {
	UUID       string
	TaskID     uint
	Version    uint64
	AttemptNo  int
	MerchantID uint
}

// IsDeliverable 仅 success 且支付确认可交付；pending_verification 及一切中间 / 失败态绝不交付。
func (r Result) IsDeliverable() bool {
	return r.Status == MerchantStatusSuccess && r.PaymentConfirmed
}

// IsInProgress 后台持续核验中的中间态：延迟后继续查询，不交付、不转人工。
// 分类唯一口径在本契约内维护，应用层只调用本方法，不再自行罗列状态串。
func (r Result) IsInProgress() bool {
	switch r.Status {
	case MerchantStatusPending, MerchantStatusProcessing, MerchantStatusChecking:
		return true
	}
	return false
}

// NeedsManualReview 是否必须转人工：failed 与未知状态。pending_verification
// 的子状态（needs_attention / failed）由应用层按 VerificationState 判定。
func (r Result) NeedsManualReview() bool {
	switch r.Status {
	case MerchantStatusFailed:
		return true
	case MerchantStatusSuccess, MerchantStatusPending, MerchantStatusProcessing,
		MerchantStatusChecking, MerchantStatusPendingVerification:
		return false
	default:
		return true
	}
}

// 实证来源标识：安全换号 / 退款准入只接受可核验证据；人工备注本身不构成证据。
const (
	// EvidenceMerchantQuery 上游商户查询返回的终止 / 未建单证据。
	EvidenceMerchantQuery = "merchant_query"
	// EvidenceLocalRecord 本地留证（受理记录、事件、库存事实）。
	EvidenceLocalRecord = "local_record"
	// EvidenceControlledReview 受控人工登记的终止证据（已登记留痕，非随手备注）。
	EvidenceControlledReview = "controlled_review"
)

// AttemptProof 是一次提交代次的安全留证，供安全换号 / 退款准入复核。
// 全部标记必须来自可核验证据；人工备注、自查结论本身不能置位任一标记。
type AttemptProof struct {
	// EvidenceSource 实证来源（EvidenceMerchantQuery / EvidenceLocalRecord / EvidenceControlledReview），空表示无证据。
	EvidenceSource string
	// TaskID 任务 ID。
	TaskID uint
	// AttemptNo 留证对应的提交代次。
	AttemptNo int
	// NoOrderCreated 上游未为本代次建立订单（无 UUID，或查询确认不存在）。
	NoOrderCreated bool
	// CardNotConsumed 预留内部卡未被核销（仍处于预留状态）。
	CardNotConsumed bool
	// GrantTerminated 旧授权已不可逆撤销或彻底失效，迟醒 Worker 无法继续使用。
	GrantTerminated bool
	// NoPendingAttempt 不存在其他在途或未决的提交尝试。
	NoPendingAttempt bool
}

// CanChangeAccount 仅当未建单、未耗卡、旧授权不可继续且无在途尝试全部成立时，
// 才允许安全换号；证据来源不可识别或任一标记缺失一律拒绝，人工备注不能绕过。
func CanChangeAccount(proof AttemptProof) bool {
	switch proof.EvidenceSource {
	case EvidenceMerchantQuery, EvidenceLocalRecord, EvidenceControlledReview:
	default:
		return false
	}
	return proof.NoOrderCreated &&
		proof.CardNotConsumed &&
		proof.GrantTerminated &&
		proof.NoPendingAttempt
}

// planPrefixes 是充值内部卡的保留前缀到套餐编码的固定映射，与卡密模块导入时的
// 前缀策略同一口径（PLUS- / PRO5- / PRO20- / PRO50-）。归属校验用它从可信卡体
// 推导本单套餐，避免把上游回执的 plan_type 当成唯一事实（缺陷 N04）。
var planPrefixes = []struct {
	prefix string
	code   string
}{
	{"PLUS-", "plus"},
	{"PRO5-", "pro5"},
	{"PRO20-", "pro20"},
	{"PRO50-", "pro50"},
}

// PlanCodeFromCardKey 从内部卡体（已解密的预留卡）推导套餐编码；非保留前缀返回空串。
func PlanCodeFromCardKey(cardKey string) string {
	normalized := strings.TrimSpace(cardKey)
	if normalized == "" {
		return ""
	}
	upper := strings.ToUpper(normalized)
	for _, p := range planPrefixes {
		if strings.HasPrefix(upper, p.prefix) {
			return p.code
		}
	}
	return ""
}
