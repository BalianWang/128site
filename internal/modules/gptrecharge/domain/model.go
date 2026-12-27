package domain

import (
	"time"

	"github.com/dujiao-next/internal/shared/money"
)

// Task 是 gpt_recharge_tasks 表的充值任务实体。
// 与任务编排相关的联系方式、授权引用、卡密快照等字段由后续任务增量迁移。
type Task struct {
	ID uint `gorm:"primarykey" json:"id"` // 主键
	// TenantID 服务端租户范围，主站使用稳定非空索引值。
	TenantID string `gorm:"type:varchar(64);not null;uniqueIndex:idx_gpt_tasks_tenant_request,priority:1" json:"tenant_id"`
	// ParentOrderID 父订单 ID；ChildOrderID 子订单 ID，一单任务唯一。
	ParentOrderID  *uint      `gorm:"index" json:"parent_order_id,omitempty"`
	ChildOrderID   uint       `gorm:"not null;uniqueIndex" json:"child_order_id"`
	RequestKey     string     `gorm:"type:varchar(64);not null;uniqueIndex:idx_gpt_tasks_tenant_request,priority:2" json:"request_key"`
	Status         Status     `gorm:"type:varchar(32);not null;index" json:"status"`
	Reason         string     `gorm:"type:varchar(255)" json:"reason,omitempty"`
	AttemptNo      int        `gorm:"not null;default:0" json:"attempt_no"`
	IdempotencyKey *string    `gorm:"type:varchar(64);uniqueIndex:idx_gpt_tasks_merchant_idem,priority:2" json:"idempotency_key,omitempty"`
	MerchantID     *uint      `gorm:"uniqueIndex:idx_gpt_tasks_merchant_idem,priority:1" json:"merchant_id,omitempty"`
	UpstreamUUID   *string    `gorm:"type:varchar(80);uniqueIndex" json:"upstream_uuid,omitempty"`
	PendingSlot    *string    `gorm:"type:varchar(128);uniqueIndex" json:"pending_slot,omitempty"`
	NextActionAt   *time.Time `gorm:"index" json:"next_action_at"`
	Version        uint64     `gorm:"not null;default:0" json:"version"`

	// BrowserDigest 当前授权浏览器凭证摘要（256 位服务端随机量的摘要）。
	BrowserDigest string `gorm:"type:varchar(128);not null;index" json:"browser_digest"`
	// RecoveryDigest 单次找回码摘要。三种形态：NULL = 未生成；裸摘要 = 在途待消费；
	// `consumed:<裸摘要>` = 已被本任务消费（转移成功），用于幂等回执与禁止重放。
	RecoveryDigest *string `gorm:"type:varchar(128)" json:"recovery_digest,omitempty"`
	// RecoveryExpiresAt 找回码有效期截止；NULL 表示无在途找回码。
	RecoveryExpiresAt *time.Time `gorm:"index" json:"recovery_expires_at,omitempty"`
	// AccessVersion 访问版本：权限转移时递增，仅作本任务内部 CAS 状态（找回码签发 /
	// 转移 / 挑战重签的版本条件）与回执审计；**不参与鉴权**——鉴权只认 TenantID +
	// BrowserDigest（缺陷 35）。在途提交代次（AttemptNo）不受其影响。
	AccessVersion uint64 `gorm:"not null;default:0" json:"access_version"`
	// ContactCiphertext 联系方式 AES-256-GCM 密文；ContactIndex 为带密钥检索索引。
	// Contact 为事务内临时明文，仅用于落库加密，本身不持久化。
	ContactCiphertext string `gorm:"type:text;not null;default:''" json:"-"`
	ContactIndex      string `gorm:"type:varchar(128);index" json:"-"`
	Contact           string `gorm:"-" json:"-"`
	// FrozenReason 争议/冻结原因；空字符串表示未冻结。
	FrozenReason string `gorm:"type:varchar(255);not null;default:''" json:"frozen_reason,omitempty"`
	// ChallengeDigest 历史列（旧授权链遗留，已无写入方）；新链在受理/退款/释放时清空，保留仅为兼容存量 schema。
	ChallengeDigest *string `gorm:"type:varchar(128)" json:"-"`
	// ChallengeExpiresAt 历史列（旧授权链遗留，已无写入方）；新链不再使用，保留仅为兼容存量 schema。
	ChallengeExpiresAt *time.Time `gorm:"index" json:"-"`
	// TargetDigest 历史列（旧授权链遗留，已无写入方）；新链在受理/退款/释放时清空，保留仅为兼容存量 schema。
	TargetDigest *string `gorm:"type:varchar(128)" json:"-"`
	// TargetAccountID 历史列（旧授权链遗留，已无写入方）；提交侧以 NULL 判定会话形状，保留仅为兼容存量 schema。
	TargetAccountID *string `gorm:"type:varchar(128)" json:"-"`
	// TargetEmailCiphertext 历史列（旧授权链遗留，已无写入方）。
	// 充值目标只来自买家提交的会话，不来自联系方式——联系信息仅用于找回与售后（缺陷 19）。
	TargetEmailCiphertext string `gorm:"type:text;not null;default:''" json:"-"`
	// GrantRefCiphertext 历史列（旧授权链遗留，已无写入方）；提交侧以空串判定会话形状，保留仅为兼容存量 schema。
	GrantRefCiphertext string `gorm:"type:text;not null;default:''" json:"-"`
	// GrantExpiresAt 历史列（旧授权链遗留，已无写入方）；新链在受理/退款/释放时清空，保留仅为兼容存量 schema。
	GrantExpiresAt *time.Time `gorm:"index" json:"-"`
	// Attributed* 是上游受理时的不可逆归属快照：只落类型与指纹，不含卡号/邮箱明文。
	// 核销时必须逐项复核，任一不符即视为不可证明归属，冻结待核而不落账（缺陷 15）。
	AttributedOrderType   string     `gorm:"type:varchar(32);not null;default:''" json:"-"`
	AttributedPlanType    string     `gorm:"type:varchar(32);not null;default:''" json:"-"`
	AttributedCardDigest  string     `gorm:"type:varchar(64);not null;default:''" json:"-"`
	AttributedEmailDigest string     `gorm:"type:varchar(64);not null;default:''" json:"-"`
	AttributedAttemptNo   int        `gorm:"not null;default:0" json:"-"`
	CreatedAt             time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt             time.Time  `gorm:"index" json:"updated_at"`
	DeletedAt             *time.Time `gorm:"index" json:"-"`
}

// TableName 指定表名。
func (Task) TableName() string {
	return "gpt_recharge_tasks"
}

// Receipt 是 gpt_recharge_receipts 表的实收记录。每笔经核实实收一行，
// 仅 FulfillmentOrderID 可空唯一地关联父单；重复款、迟到款单独成行。
type Receipt struct {
	ID                 uint         `gorm:"primarykey" json:"id"`
	Provider           string       `gorm:"type:varchar(32);not null;uniqueIndex:idx_gpt_receipts_provider_merchant_trade,priority:1" json:"provider"`
	MerchantAccount    string       `gorm:"type:varchar(128);not null;uniqueIndex:idx_gpt_receipts_provider_merchant_trade,priority:2" json:"merchant_account"`
	ChannelTradeNo     string       `gorm:"type:varchar(128);not null;uniqueIndex:idx_gpt_receipts_provider_merchant_trade,priority:3" json:"channel_trade_no"`
	GatewayOrderNo     string       `gorm:"type:varchar(64);index" json:"gateway_order_no,omitempty"`
	PaymentID          *uint        `gorm:"index" json:"payment_id,omitempty"`
	OrderID            *uint        `gorm:"index" json:"order_id,omitempty"`
	FulfillmentOrderID *uint        `gorm:"uniqueIndex" json:"fulfillment_order_id,omitempty"`
	Amount             money.Amount `gorm:"type:decimal(20,2);not null;default:0" json:"amount"`
	Currency           string       `gorm:"type:varchar(8);not null" json:"currency"`
	EvidenceSource     string       `gorm:"type:varchar(32)" json:"evidence_source,omitempty"`
	ProofKind          string       `gorm:"type:varchar(32);index" json:"proof_kind,omitempty"`
	Disposition        string       `gorm:"type:varchar(32);index" json:"disposition,omitempty"`
	AuditReason        string       `gorm:"type:varchar(64);index" json:"audit_reason,omitempty"`
	RefundRequestNo    *string      `gorm:"type:varchar(64)" json:"refund_request_no,omitempty"`
	ChannelRefundNo    *string      `gorm:"type:varchar(128);uniqueIndex" json:"channel_refund_no,omitempty"`
	// ReversalAmount 已登记的外部冲正扣回金额（全额冲正等于原实收，部分冲正小于原实收）；
	// NULL 表示未冲正。重放核对靠它与渠道冲正号一起判定同一事实，避免同号换金额被当成
	// 重复通知静默放过（缺陷 N07）。
	ReversalAmount *money.Amount `gorm:"type:decimal(20,2)" json:"reversal_amount,omitempty"`
	// ConflictAmount / ConflictEvidenceRef 记录同一交易号上最近一次与既有实收互相矛盾的
	// 观测金额与脱敏来源：重复/异常款自身的金额波动单独留痕，作为判断"主款是否有风险"
	// 的依据，不得改写成既有行的金额（缺陷 N10）。
	ConflictAmount      *money.Amount `gorm:"type:decimal(20,2)" json:"conflict_amount,omitempty"`
	ConflictEvidenceRef string        `gorm:"type:varchar(255);not null;default:''" json:"conflict_evidence_ref,omitempty"`
	// 退款经办与核验留痕：认领人、认领时间、核验时间、脱敏证据引用与终止依据。
	// 与任务事件互补——异常款没有任务事件，认领人只能落在收款行上（缺陷 16）。
	RefundOperatorID        *uint      `gorm:"index" json:"refund_operator_id,omitempty"`
	RefundVerifiedBy        *uint      `gorm:"index" json:"refund_verified_by,omitempty"`
	RefundClaimedAt         *time.Time `json:"refund_claimed_at,omitempty"`
	RefundVerifiedAt        *time.Time `json:"refund_verified_at,omitempty"`
	RefundEvidenceRef       string     `gorm:"type:varchar(255);not null;default:''" json:"refund_evidence_ref,omitempty"`
	RefundTerminationRef    string     `gorm:"type:varchar(255);not null;default:''" json:"refund_termination_ref,omitempty"`
	RefundChannelTerminated bool       `gorm:"not null;default:false" json:"refund_channel_terminated"`
	// RefundHistory 是追加式的退款事实流水（JSON 数组）：每次认领、终止核实、落账、
	// 冲正都追加一条，绝不清空。重领只追加新请求，不复用也不抹掉上一次的终止依据，
	// 否则"谁在什么依据下终止过"在第二次认领后无从追溯（缺陷 N15）。
	RefundHistory string     `gorm:"type:text;not null;default:''" json:"refund_history,omitempty"`
	CreatedAt     time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt     time.Time  `gorm:"index" json:"updated_at"`
	DeletedAt     *time.Time `gorm:"index" json:"-"`
}

// TableName 指定表名。
func (Receipt) TableName() string {
	return "gpt_recharge_receipts"
}

// Event 是 gpt_recharge_events 表的任务事件记录。关键转换与业务更新同事务追加，
// 按任务与代次去重，不记录原始请求响应。
type Event struct {
	ID          uint    `gorm:"primarykey" json:"id"`
	TaskID      uint    `gorm:"not null;index" json:"task_id"`
	AttemptNo   int     `gorm:"not null;default:0;index" json:"attempt_no"`
	Event       string  `gorm:"type:varchar(32);not null" json:"event"`
	FromStatus  Status  `gorm:"type:varchar(32)" json:"from_status,omitempty"`
	ToStatus    Status  `gorm:"type:varchar(32)" json:"to_status,omitempty"`
	Operator    string  `gorm:"type:varchar(64)" json:"operator,omitempty"`
	EvidenceRef string  `gorm:"type:varchar(255)" json:"evidence_ref,omitempty"`
	DedupKey    *string `gorm:"type:varchar(128);uniqueIndex" json:"dedup_key,omitempty"`
	// FailureHTTPStatus / FailureCode 记录本次明确失败冻结事件的原始 HTTP 状态与业务码；
	// 0 表示缺失（未收到可信响应或非提交链路失败）。结构化留存供退款裁决与未耗证明做
	// 机器判定，不解析上游自由文本；二者均不记录响应原文。
	FailureHTTPStatus int       `gorm:"not null;default:0" json:"-"`
	FailureCode       int       `gorm:"not null;default:0" json:"-"`
	At                time.Time `gorm:"index" json:"at"`
	CreatedAt         time.Time `gorm:"index" json:"created_at"`
}

// TableName 指定表名。
func (Event) TableName() string {
	return "gpt_recharge_events"
}
