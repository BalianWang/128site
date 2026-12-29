package contract

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
)

// 只读补查的脱敏结论（缺陷 5 / S04）。后台此前只能看到"已经查过"这个布尔，
// 查到了什么（未查到 / 结果冲突 / 上游称成功）要么只进日志、要么只进告警，
// 运营在详情页拿不到判断依据。结论只描述"这次查到了什么"，不含上游自由文本与
// 任何支付凭据，也不改变账务事实（不自动核销）。
const (
	RequeryOutcomeNotFound          = "not_found"
	RequeryOutcomeConflict          = "conflict"
	RequeryOutcomeUpstreamSucceeded = "upstream_succeeded"
	RequeryOutcomeUpstreamStatus    = "upstream_status"
)

// RequeryConclusion 是一次只读补查的结论。
type RequeryConclusion struct {
	Outcome   string    `json:"outcome"`
	Status    string    `json:"status,omitempty"`
	AttemptNo int       `json:"attempt_no"`
	At        time.Time `json:"at"`
}

// Detail 返回写入任务事件的证据串：沿用既有 manual_requery: 前缀口径，
// 使历史留痕与新版结论可以互相还原。
func (c RequeryConclusion) Detail() string {
	switch c.Outcome {
	case RequeryOutcomeNotFound:
		return "manual_requery:missing"
	case RequeryOutcomeConflict:
		return "manual_requery:conflict"
	case RequeryOutcomeUpstreamSucceeded:
		return "manual_requery:" + c.Status + ":deliverable"
	default:
		return "manual_requery:" + c.Status
	}
}

// RequeryConclusionFromDetail 从任务事件的证据串还原结论（详情页回读用）。
// 不认识的形态返回 ok=false：宁可什么都不显示，也不猜一个结论。
func RequeryConclusionFromDetail(detail string, attemptNo int, at time.Time) (RequeryConclusion, bool) {
	text := strings.TrimSpace(detail)
	const prefix = "manual_requery:"
	if !strings.HasPrefix(text, prefix) {
		return RequeryConclusion{}, false
	}
	rest := strings.TrimPrefix(text, prefix)
	conclusion := RequeryConclusion{AttemptNo: attemptNo, At: at}
	switch {
	case rest == "missing":
		conclusion.Outcome = RequeryOutcomeNotFound
	case rest == "conflict":
		conclusion.Outcome = RequeryOutcomeConflict
	case strings.HasSuffix(rest, ":deliverable"):
		conclusion.Outcome = RequeryOutcomeUpstreamSucceeded
		conclusion.Status = strings.TrimSuffix(rest, ":deliverable")
	case rest != "":
		conclusion.Outcome = RequeryOutcomeUpstreamStatus
		conclusion.Status = rest
	default:
		return RequeryConclusion{}, false
	}
	return conclusion, true
}

// RefundDecision 是财务对明确失败任务登记的可退款裁决快照：绑定任务、版本、代次、当前
// 冻结原因、收款行、证据引用与经办人。裁决后版本 / 代次 / 冻结原因一旦变化，旧裁决失效。
type RefundDecision struct {
	TaskID       uint
	ReceiptID    uint
	Version      uint64
	AttemptNo    int
	FrozenReason string
	EvidenceRef  string
	Operator     string
	At           time.Time
}

// OutboundEvidence 某一代次留下的受理引用（上游单号）事实；用于判断是否有其它尝试用过
// 本单预留卡外发。只含代次与受控关联号，不含请求 / 凭据原文。
type OutboundEvidence struct {
	AttemptNo    int
	UpstreamUUID string
}

// Store 是充值领域在持久化端口上的窄接口。绑定同一事务的实现由
// gormstore 提供，应用层不感知具体 ORM 连接。
type Store interface {
	// Claim 按版本条件把任务从 from 迁移到 to，并在同一事务内追加事件。
	// 版本或当前状态不匹配、迁移不被状态机允许时返回 (false, nil)。
	Claim(id uint, version uint64, from, to domain.Status, now time.Time) (bool, error)

	// ResumeExpiredReview 会话过期类人工复核单的受控恢复：复核版本 / 原状态（manual_review）
	// 与冻结原因（FrozenReasonSessionExpired）后，清冻结原因回到 awaiting_auth；
	// 条件不命中返回 (false, nil)。不推进提交代次、不清空在途授权材料。
	ResumeExpiredReview(id uint, expectedVersion uint64, now time.Time) (bool, error)

	// SupersedeSessionForOrder 释放目标订单旧会话绑单：旧行未擦除时按 superseded 擦除
	// （清密文、置 erased、写 erased_at），已擦除行只释放 order_id；命中一行返回 true。
	SupersedeSessionForOrder(orderID uint, now time.Time) (bool, error)

	// CreateTask 在调用方事务内落库待付款任务。
	CreateTask(task *domain.Task) error
	// GetTaskByRequestKey 按站点 + 购买请求键查询任务；不存在返回 (nil, nil)。
	GetTaskByRequestKey(tenantID, requestKey string) (*domain.Task, error)
	// GetTaskByPendingSlot 按站点 + 未付占位摘要查询在途任务；不存在返回 (nil, nil)。
	GetTaskByPendingSlot(tenantID, slot string) (*domain.Task, error)
	// GetTaskByChildOrderID 按子订单 ID 查询任务；不存在返回 (nil, nil)。
	GetTaskByChildOrderID(childID uint) (*domain.Task, error)
	// GetTaskByParentOrderID 按父订单 ID 查询任务；不存在返回 (nil, nil)。
	GetTaskByParentOrderID(parentOrderID uint) (*domain.Task, error)
	// ListTasksByContactIndex 按站点 + 联系方式检索索引查询任务；找回码匹配在应用层完成。
	ListTasksByContactIndex(tenantID, contactIndex string) ([]*domain.Task, error)
	// ContactIndex 计算联系方式的带密钥检索索引：下单回放只比对索引，不落明文、不反查。
	// 索引密钥缺失时返回错误（fail-closed，绝不以空索引放行身份比对）。
	ContactIndex(contact string) (string, error)
	// SessionRefDigest 计算会话 ref 的带密钥摘要：下单事务内按摘要定位会话行；
	// 明文 ref 不落库、不可反查。索引密钥缺失时返回错误（fail-closed）。
	SessionRefDigest(ref string) (string, error)
	// IssueRecoveryDigest 条件写入找回码摘要与有效期；条件含访问版本、可转移状态与冻结判定，
	// 版本 / 状态 / 冻结不匹配时影响行数为 0。调用方须先校验当前访问持有权。
	IssueRecoveryDigest(id uint, expectedVersion uint64, digest string, expiresAt time.Time, now time.Time) error
	// TransferOnRecovery 在事务内复核原码摘要、状态、冻结、有效期与访问版本后消费旧找回码、
	// 绑定目标浏览器摘要、递增访问版本与代次并把排队任务退回待授权；条件不匹配时返回 (false, nil)。
	TransferOnRecovery(id uint, expectedVersion uint64, codeDigest, targetDigest string, now time.Time) (bool, error)
	// ClearPendingSlot 清空任务未付占位摘要，付款或关单后调用。
	ClearPendingSlot(id uint, now time.Time) error

	// CreateReceipt 在调用方事务内落库实收/异常款记录。
	CreateReceipt(receipt *domain.Receipt) error
	// InsertPendingReceipt 尝试插入待核流水。唯一键已存在时返回 false，调用方须锁定并核对原行。
	InsertPendingReceipt(receipt *domain.Receipt) (bool, error)
	// GetReceiptByTrade 按商户和交易号查询收款行，在当前事务内锁定待核行。
	GetReceiptByTrade(provider, merchantAccount, channelTradeNo string) (*domain.Receipt, error)
	// PromotePendingReceipt 把同号的待核证据行原子转正为已归属实收（缺陷 N09）：
	// 只在原行处置仍为 pending_evidence 时更新归属与处置，命中一行返回 true。
	// 待核行从未归属任何支付或父单，不是"已归属他单"，不能被跨单冲突判据误撞。
	PromotePendingReceipt(pendingID uint, receipt *domain.Receipt) (bool, error)
	// PromotePendingReceiptToException 把同号的待核证据行原子转成异常实收行：
	// 绑定原支付与父单、履约归属保持为空（异常款不参与履约），处置改为 exception。
	// 只在原行仍是 pending_evidence 时更新，命中一行返回 true（缺陷 N09 / R01）。
	PromotePendingReceiptToException(pendingID uint, receipt *domain.Receipt) (bool, error)
	// MarkPendingReceiptConflict 在待核证据行上落持久冲突标记（缺陷 1A）：同一渠道交易号
	// 出现互相矛盾的证据时，冲突事实必须在拒绝本次调用之前**落库并提交**，否则下一次重放
	// 只看单侧证据就能推翻上一次判定并把订单推进。标记写到 audit_reason（
	// domain.ReceiptAuditReasonEvidenceConflict，与既有原因串成因果链）并留痕差异金额与
	// 脱敏来源；处置仍是 pending_evidence——它既没归属、也不形成实收资格，但 Promote*
	// 的条件更新会因该标记而不再成立。条件更新要求原行仍是待核行且尚未标记，命中返回 true。
	MarkPendingReceiptConflict(pendingID uint, conflict *domain.Receipt) (bool, error)
	// RecordReceiptAmountConflict 在同一交易号的既有收款行上留痕最近一次矛盾观测
	// （差异金额 + 脱敏来源），不改写原金额/币种，也不改变处置（缺陷 N10）。
	RecordReceiptAmountConflict(receiptID uint, amount money.Amount, evidenceRef string, now time.Time) error

	// GetAttributedReceipt 按履约父单查询已归属实收；不存在返回 (nil, nil)。
	GetAttributedReceipt(fulfillmentOrderID uint) (*domain.Receipt, error)
	// GetReceiptByIDForUpdate 锁内读取收款行；不存在返回 (nil, nil)。
	GetReceiptByIDForUpdate(id uint) (*domain.Receipt, error)
	// ClaimReceiptRefund 条件认领收款行退款：仅在原处置为 attributed/exception 且尚无
	// 请求号时写入退款请求号与经办人快照；命中一行返回 true。
	ClaimReceiptRefund(receipt *domain.Receipt, requestNo, operator string, operatorID uint, now time.Time) (bool, error)
	// ConfirmReceiptRefund 渠道退款核实到账后落账：处置置 refunded，持久化可选渠道退款号。
	ConfirmReceiptRefund(receipt *domain.Receipt, proof RefundProof, now time.Time) error
	// MarkReceiptReversed 登记渠道外部全额冲正：处置置 reversed，扣回金额（等于原实收）、
	// 脱敏证据引用、核验人与核验时间一并落库，原实收事实不变。
	MarkReceiptReversed(receipt *domain.Receipt, reversalAmount money.Amount, channelRefundNo, evidenceRef string, operatorID uint, now time.Time) error
	// MarkReceiptPartiallyReversed 登记渠道外部部分冲正（少收）：处置置 partial_reversed，
	// 原实收金额与交付事实不变，扣回金额落独立列、证据引用与核验人一并留痕。
	// 仅在 attributed / exception 且本地无在途退款时可写；否则返回 ErrRefundNotEligible。
	MarkReceiptPartiallyReversed(receipt *domain.Receipt, clawback money.Amount, channelRefundNo, evidenceRef string, operatorID uint, now time.Time) error
	// ResolveUnpaidReceiptRefund 未决退款核实终止且确证未退后解冻：只清除在途退款标记并
	// 记录审计原因，**不改写处置**——收款行原处置（attributed / exception）就是它的归属
	// 事实，解冻后必须原样保留，否则任务回到可履约状态却查不到 attributed 收款行。
	ResolveUnpaidReceiptRefund(receipt *domain.Receipt, proof RefundProof, now time.Time) error
	// ListReceiptsByOrderID 按父单检索全部收款行（含异常款），供退款额度与对账复核。
	ListReceiptsByOrderID(orderID uint) ([]*domain.Receipt, error)
	// FreezeTask 冻结任务：渠道外部冲正或同流水实收冲突都走这里。状态边允许时推进到
	// manual_review，否则保留原状态仅置冻结原因（只补空，不覆盖首个原因）；保留已受理
	// UUID 与历史交付事实，不释放预留卡。冻结后旧领取 / 授权 / 提交 / 落账条件均不成立。
	FreezeTask(task *domain.Task, reason, evidenceRef string, now time.Time) (bool, error)
	// ClaimRefundTransition 退款链路任务状态 CAS：复核版本 / 原状态后推进到目标状态并
	// 追加带经办人的事件；状态机不允许的迁移返回 (false, nil)。
	ClaimRefundTransition(task *domain.Task, from, to domain.Status, operator string, now time.Time) (bool, error)
	// RecordRefundDecision 同事务登记一条可退款裁决事件：绑定任务、版本、代次、当前冻结
	// 原因、收款行、证据引用与经办人。任务终态或收款行不匹配时不登记。
	RecordRefundDecision(task *domain.Task, receiptID uint, evidenceRef, operator string, now time.Time) (bool, error)
	// LatestRefundDecision 读取任务最近一条退款裁决；没有裁决返回 (nil, nil)。
	LatestRefundDecision(taskID uint) (*RefundDecision, error)
	// ClaimRefundAfterDecision 已裁决的明确失败冻结专用 CAS：复核版本 / 原状态 / 冻结
	// 原因 / 收款行后 manual_review → refund_pending，清除本次失败冻结（审计事件保留），
	// 版本 +1；条件不命中返回 (false, nil)。
	ClaimRefundAfterDecision(task *domain.Task, receiptID uint, operator string, now time.Time) (bool, error)
	// RestoreManualReviewAfterUnpaid 已外发任务被证实未打款后退回人工复核：按审计恢复的
	// 失败类别重新冻结并推进版本，旧裁决随之失效；CAS 绑定 refund_pending + 当前版本 /
	// 代次，条件不命中返回 (false, nil)。未恢复出失败类别时由调用方传入阻断用冻结原因。
	RestoreManualReviewAfterUnpaid(task *domain.Task, frozenReason, operator string, now time.Time) (bool, error)

	// GetTaskByID 按主键查询任务；不存在返回 (nil, nil)。
	GetTaskByID(id uint) (*domain.Task, error)
	// ListTasksFiltered 按过滤条件分页列出任务，供后台复核；返回当前页任务与满足条件的总数。
	ListTasksFiltered(filter TaskListFilter) ([]*domain.Task, int64, error)
	// ListReceiptsFiltered 按过滤条件分页列出实收行，供财务复核；返回当前页收款行与总数。
	ListReceiptsFiltered(filter ReceiptListFilter) ([]*domain.Receipt, int64, error)
	// ListTasksByParentOrderIDs 按父订单 ID 批量反查任务；供后台收款行补挂任务嵌套视图。
	ListTasksByParentOrderIDs(orderIDs []uint) ([]*domain.Task, error)
	// ClaimSubmit 事务内把 queued 原子领取到 submitting，固化本代次幂等键、
	// 执行租约与不可变意图事件；版本 / 状态 / 冻结 / 在途条件不匹配返回 (false, nil)。
	ClaimSubmit(id uint, expectedVersion uint64, attemptNo int, idempotencyKey string, leaseAt, now time.Time) (bool, error)
	// ReleaseSubmitForExpiredGrant 撤销一次"授权已过期"的领取（缺陷 N08 / S02）：把
	// submitting 退回 awaiting_auth，推进版本与提交代次并清空在途授权材料、幂等键与租约，
	// 使本次领取彻底作废、下代次重新走授权。这是外呼前的最后一道闸门的反向动作：只有
	// 本次领取（版本 / 代次 / 状态 / 未绑定 UUID / 未冻结）全部匹配才生效，命中返回 true；
	// 不匹配说明已被并发推进（例如受理回包已落库），调用方按冲突处理，绝不撤销。
	ReleaseSubmitForExpiredGrant(id uint, expectedVersion uint64, attemptNo int, reason string, now time.Time) (bool, error)
	// RecordAccepted 事务内保存受理 UUID、擦除在途授权与挑战，并 submitting→processing；
	// 版本 / 状态 / 已绑定 UUID 不匹配返回 (false, nil)。
	RecordAccepted(id uint, expectedVersion uint64, accepted Accepted, attribution Attribution, now time.Time) (bool, error)
	// MarkManualReview 事务内把不确定结果冻结到 manual_review，保留脱敏证据；
	// 不擦除已有授权事实。版本 / 状态不匹配返回 (false, nil)。failure 携带本次明确失败的
	// 原始 HTTP 状态与业务码（未知 / 非提交链路失败传零值），随冻结事件结构化留存。
	MarkManualReview(id uint, expectedVersion uint64, attemptNo int, reason, evidenceRef string, failure domain.FailureEvidence, now time.Time) (bool, error)
	// LatestDefiniteFailureEvidence 读取指定代次最近一条明确失败冻结事件的受控证据；
	// 没有事件、代次不符或证据字段缺失时返回 (nil, nil)。
	LatestDefiniteFailureEvidence(taskID uint, attemptNo int) (*domain.FailureEvidence, error)
	// ListTaskOutboundEvidence 列出任务全部代次留下的受理引用事件（accepted_evidence /
	// late_evidence），供未耗证明判断是否有其它尝试用过本单预留卡外发。
	ListTaskOutboundEvidence(taskID uint) ([]OutboundEvidence, error)
	// RecordHoldRisk 登记退款后保留预占的风险原因事件（受控 token + 脱敏引用），
	// 不改状态；供对账 / 人工跟进审计。
	RecordHoldRisk(taskID uint, attemptNo int, reasonToken, evidenceRef string, now time.Time) (bool, error)
	// HasOtherAttemptFailureEvidence 是否存在其它代次的明确失败冻结事件：说明本单曾在
	// 旧代次外发过，不能按"从未外发"回池。
	HasOtherAttemptFailureEvidence(taskID uint, currentAttempt int) (bool, error)
	// RequeueForAuthorization 事务内把"授权已失效"的排队任务退回 awaiting_auth 并推进代次，
	// 作废旧代次的队列投递；供领取阶段发现授权过期 / 被清空时受控兜底，避免任务永远卡在 queued。
	RequeueForAuthorization(id uint, expectedVersion uint64, attemptNo int, reason string, now time.Time) (bool, error)
	// FreezeLateEvidence 登记旧代次迟到结果的脱敏证据并尽力冻结任务：证据事件按
	// task+attempt 去重，无论冻结 CAS 是否命中都落库；冻结用重读后的当前版本/状态 CAS。
	// 不覆盖当前代次、UUID 与状态事实；返回是否冻结成功。
	FreezeLateEvidence(id uint, attemptNo int, reason, evidenceRef string, now time.Time) (bool, error)
	// RecordAcceptedEvidence 登记"受理异常现场的上游受理引用"：只落证据事件，不改状态、
	// 不推进版本、不写 upstream_uuid。用于受理归属校验失败但回包确实带着上游单号的情况——
	// 单号是资产，必须先留证，后台才能对本代次做只读补查（缺陷 N08 残留）。
	// 事件按 task+attempt+kind 去重；返回是否新写入。
	RecordAcceptedEvidence(id uint, attemptNo int, reason, upstreamUUID string, now time.Time) (bool, error)
	// LatestLateAccepted 取本代次受理引用证据（迟到回包 / 受理异常现场）里的上游 UUID，
	// 没有返回空串：这些路径下任务 upstream_uuid 恒为空，后台只读补查靠它找回原请求。
	// 上游报错类证据不带可补查的请求标识，仍按不可补查处理。
	LatestLateAccepted(id uint, attemptNo int) (string, error)

	// Settle 在上游确认成功后同一事务内完成落账：复核实收归属、状态 / 代次 / UUID / 持卡
	// 与唯一交付，核销一张预留内部卡，写唯一安全交付，同步父子单并把任务推进到 succeeded。
	// 终态、代次 / 版本 / 状态 / 冻结 / UUID 不符或前置事实不满足时返回 (false, nil)（此时
	// 尚无任何写操作）；一旦开始写（核销卡 / 交付 / 父子单）而末尾任务 CAS 未命中，必须返回
	// ErrSettleConflict 让整个事务回滚——绝不允许部分提交后按"未命中"静默返回。
	// 不重复核销、不重复交付。
	Settle(taskID uint, expectedVersion uint64, attemptNo int, result Result, now time.Time) (bool, error)
	// MarkReviewAfterQuery 把 processing / verification 任务按上游查询结果冻结到
	// manual_review，保留脱敏证据；版本 / 状态 / 冻结不匹配返回 (false, nil)。
	MarkReviewAfterQuery(id uint, expectedVersion uint64, attemptNo int, reason, evidenceRef string, now time.Time) (bool, error)
	// RecordAdminReview 登记后台人工复核结论（原因 + 脱敏证据引用 + 经办人），
	// 终态任务拒绝；不强制状态迁移，仅记录结论并追加事件。
	RecordAdminReview(id uint, reason, evidenceRef, operator string, now time.Time) (bool, error)
	// DecryptContactCiphertext 解密联系方式密文；仅后台授权审计留痕场景调用，
	// 明文不落库、不进日志。密钥缺失或密文损坏返回错误。
	DecryptContactCiphertext(ciphertext string) (string, error)

	// RecordRequeryEvidence 只追加一条人工补查证据事件（不改状态、版本、代次与卡片事实）；
	// 供"已外发只允许查原请求"的补查留痕使用（缺陷 22）。
	RecordRequeryEvidence(id uint, attemptNo int, detail string, now time.Time) error
	// LatestRequeryEvidence 读取任务最近一次只读补查留痕（事件 manual_requery），供后台
	// 详情页回读脱敏结论；没有则返回 (nil, nil)。只读，不产生任何状态变化。
	LatestRequeryEvidence(taskID uint) (*domain.Event, error)
	// RecordRecheckFailure 按父单定位任务并追加一条关单前查证失败事件；返回当前连续失败
	// 次数（含本次）。任务不存在时返回 (0, nil)，调用方按未命中处理。
	RecordRecheckFailure(parentOrderID uint, now time.Time) (consecutive int, err error)
	// MarkRecheckReview 把查证连续失败达上限的待付任务打人工复核标记（复用既有冻结入口；
	// 状态边不允许时保留待付态，仅置冻结原因）。已被其它原因冻结时返回 (false, nil)，
	// 不覆盖首个冻结原因。
	MarkRecheckReview(parentOrderID uint, reason string, now time.Time) (bool, error)
	// ReleaseExpiredQueued 原子撤销过期授权：queued 且未外发（无上游 UUID）的任务回到
	// awaiting_auth，清挑战 / 授权 / 目标，推进版本与代次，写事件 grant_expired_release。
	// 条件复核版本 / 状态 / 冻结 / 未外发；未命中返回 (false, nil)。
	ReleaseExpiredQueued(id uint, expectedVersion uint64, now time.Time) (bool, error)
	// ListExpiredQueued 列出授权已过期且未外发的排队任务，按主键升序、afterID 之后分页。
	ListExpiredQueued(now time.Time, afterID uint, limit int) ([]*domain.Task, error)
	// ListExpiredPendingParents 列出"订单侧待支付且已到到期时间"的充值任务承载父单，
	// 按任务主键升序、afterID 之后分页。用于兜住超时取消消息丢失（下单事务提交后宕机、
	// 延迟消息遗失）：补偿扫描按同一入口取消，已付 / 已关单不在此列（缺陷 37）。
	ListExpiredPendingParents(now time.Time, afterID uint, limit int) ([]ExpiredPendingParent, error)

	// ListDueQueued 列出到期可提交的排队任务（next_action_at 为空或已到期），按主键升序、afterID 之后分页。
	ListDueQueued(now time.Time, afterID uint, limit int) ([]*domain.Task, error)
	// ListDueInProgress 列出到期待查询的在途任务（processing / verification，已绑定 UUID），按主键升序、afterID 之后分页。
	ListDueInProgress(now time.Time, afterID uint, limit int) ([]*domain.Task, error)
	// ListExpiredSubmitting 列出领取租约已过期的 submitting 任务（next_action_at 即租约截止），按主键升序分页。
	ListExpiredSubmitting(now time.Time, afterID uint, limit int) ([]*domain.Task, error)
	// ListStuckInFlight 列出超过 stallAfter 无进展的在途任务（processing / verification），按主键升序分页。
	ListStuckInFlight(now time.Time, stallAfter time.Duration, afterID uint, limit int) ([]*domain.Task, error)
	// ListAttributedDueTasks 找出已归属收款行、任务仍在 queued/submitting 且 next_action_at 已到期的
	// "已付未推进"任务；按主键升序分页。补偿只重排下次动作，不重放建单。
	ListAttributedDueTasks(now time.Time, afterID uint, limit int) ([]*domain.Task, error)
	// ScheduleNextAction 条件推进下次动作时间；版本 / 状态不匹配返回 (false, nil)。
	ScheduleNextAction(id uint, expectedVersion uint64, nextAt time.Time, now time.Time) (bool, error)

	// CreateSession 在调用方事务内落库充值会话；PayloadCiphertext 是唯一密文列，
	// 会话原文不落库、不设独立明文列。
	CreateSession(session *domain.Session) error
	// GetSessionByRefDigest 按 ref 带密钥摘要查询会话；不存在返回 (nil, nil)。
	GetSessionByRefDigest(refDigest string) (*domain.Session, error)
	// GetSessionByOrderID 按绑定订单 ID 查询会话；不存在返回 (nil, nil)。
	GetSessionByOrderID(orderID uint) (*domain.Session, error)
	// BindSessionToOrder 条件把会话绑定到订单：仅 attached 且尚未绑单可绑定；CAS 命中一行返回 true，
	// 状态不符或已绑单返回 (false, ErrSessionOrderConflict)。
	BindSessionToOrder(sessionID, orderID uint, now time.Time) (bool, error)
	// MarkSessionConsumed 标记会话已提交上游：清空密文、置 consumed 与 consumed_at；
	// 条件不命中返回 (false, ErrSessionNotAttachable)。
	MarkSessionConsumed(sessionID uint, now time.Time) (bool, error)
	// EraseSession 清空密文并置 erased，写 erased_at 与 erase_reason；条件不命中返回 (false, ErrSessionNotAttachable)。
	EraseSession(sessionID uint, reason string, now time.Time) (bool, error)
	// ExpireSession TTL 到期回收：仅 attached/consumed 可命中，清空密文、置 expired、
	// 写 erased_at 与 erase_reason=expired；状态已并发变化返回 (false, nil)，数据库错误返回 error。
	ExpireSession(sessionID uint, now time.Time) (bool, error)
	// EraseSessionByOrderID 按绑定订单 ID 擦除会话凭据：清空密文、置 erased、写 erased_at
	// 与 erase_reason。未绑定 / 已终态（并发已擦除等）幂等返回 (false, nil)，只有数据库
	// 错误返回 error；miss 不视为失败（与按 sessionID 的 EraseSession 语义不同）。
	EraseSessionByOrderID(orderID uint, reason string, now time.Time) (bool, error)
	// ListExpiredSessions 列出 attached / consumed 且已到期的会话，按主键升序、afterID 之后分页；
	// 已擦除 / 已到期终态不在扫描集合内。
	ListExpiredSessions(now time.Time, afterID uint, limit int) ([]*domain.Session, error)
	// ListAwaitingAuthPaidBefore 列出 awaiting_auth 且父单 paid_at <= paidBefore 的任务，
	// 按任务主键升序、afterID 之后分页。窗口只按父单不可变 paid_at 计算，不读任务
	// updated_at / created_at；扫描结果只用于待办与告警，不触发状态迁移、冻结或释放。
	ListAwaitingAuthPaidBefore(paidBefore time.Time, afterID uint, limit int) ([]AwaitingAuthOverdueTask, error)
}

// RechargeVersionResolver 按商户解析接口协议版本；供补偿分组 fail-closed 使用。
// 装配归 T13；缺实现时补偿扫描按未知版本跳过该批外呼。
type RechargeVersionResolver interface {
	RechargeMerchantVersion(merchantID uint) (string, error)
}

// RechargeTaskQueue 充值异步任务入队端口（T12）。提交 / 查询载荷仅携带任务 ID 与代次，
// 周期补偿不带业务凭证；实现位于模块基础设施队列适配器。
type RechargeTaskQueue interface {
	// EnqueueSubmit 入队建单任务；delay 为首次延迟。建单任务禁自动重试由实现固定。
	EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error
	// EnqueueQuery 入队单笔查询任务；delay 为退避延迟。
	EnqueueQuery(taskID uint, attempt int, delay time.Duration) error
	// EnqueueReconcile 入队一次周期补偿扫描。
	EnqueueReconcile() error
}

// RechargeCoordinator 共享协调原语：任务入队、外呼额度、共享心跳与队列状态。
// 所有 Redis 操作均在数据库事务之外；Redis 不可用时额度取失败保持排队、收款不依赖 Redis。
// 判活只认共享心跳新鲜度，进程内调度器启动位不作为跨进程事实。
type RechargeCoordinator interface {
	RechargeTaskQueue
	SubmitGate
	// MarkAlive 在一次成功扫描完成后写入本环境 / 本队列共享心跳；扫描未成功不得写。
	MarkAlive(ctx context.Context) error
	// LastAlive 读取最近一次成功扫描心跳；不存在或读取失败返回零值与错误。
	LastAlive(ctx context.Context) (time.Time, error)
	// QueueEnabled 队列配置是否启用。队列禁用时入队返回 nil，但不得被当作可用。
	QueueEnabled() bool
	// RateLimiterAvailable 共享限流（Redis）是否可达；不可用时新收款 fail-closed。
	RateLimiterAvailable(ctx context.Context) (bool, error)
}

// RechargeTx 由已绑定事务的工作单元实现，用于在既有订单/支付事务内
// 获取充值领域端口；缺能力时调用方中止充值事务。
type RechargeTx interface {
	Recharge() Store
}

// SessionEraser 是订单取消/关闭与退款路径在业务动作成功后，尽力而为擦除绑定会话
// 凭据的窄端口。实现为 gpt 仓储；擦除是善后清理，失败不得回滚或阻断调用方事务与结果。
type SessionEraser interface {
	// GetSessionByOrderID 按绑定订单 ID 查询会话；不存在返回 (nil, nil)。
	GetSessionByOrderID(orderID uint) (*domain.Session, error)
	// EraseSessionByOrderID 按绑定订单 ID 擦除；未绑定 / 已终态幂等返回 (false, nil)。
	EraseSessionByOrderID(orderID uint, reason string, now time.Time) (bool, error)
}

// ErrSettleConflict 落账事务内任务 CAS 未命中（并发推进 / 旧代次 / 已被冻结）：
// 已发生的写操作必须随事务回滚，调用方按冲突重查，不得当成"无需处理"。
// 任务冻结原因：落库为审计事实，按来源区分，后台据此人工复核。
const (
	// FreezeReasonReceiptConflict 同一渠道流水号的实收事实互相矛盾（金额 / 币种 / 归属）。
	FreezeReasonReceiptConflict = "receipt_conflict"
	// FreezeReasonChannelReversal 渠道外部全额冲正（已扣回全部资金）。
	FreezeReasonChannelReversal = "channel_reversal"
	// FreezeReasonPartialReversal 渠道外部部分冲正（少收），需人工核对后再决定处置。
	FreezeReasonPartialReversal = "partial_reversal"
	// FreezeReasonRecheckInconclusive 关单前网关查证连续失败（超时 / 上游 5xx / 缺交易号
	// 等待核不明）：fail-closed 不关单、不放卡，打人工复核标记。任务仍是待付态，晚到
	// 实收归属链路不受该标记阻断。
	FreezeReasonRecheckInconclusive = "recheck_inconclusive"
)

// RecheckFailureEvent 关单前查证失败留痕事件名：按任务计数连续失败次数，达到上限后
// 打人工复核标记。事件只记受控类别，不落上游自由文本与支付凭据。
const RecheckFailureEvent = "order_recheck_failed"

// RecheckFlagClearedEvent 临时复核标记被权威证据清除的留痕事件名：任务认领进入履约时
// 清掉 FreezeReasonRecheckInconclusive，事件只记受控令牌，不落上游自由文本。
const RecheckFlagClearedEvent = "recheck_flag_cleared"

var ErrSettleConflict = errors.New("recharge settle conflict")

// ErrFreezeNotApplied 冻结任务的 CAS 未命中（任务版本 / 状态已被并发推进）：冻结意图
// 未落地，调用方必须让当前事务回滚后重查重试，不得当作"已冻结"继续。
var ErrFreezeNotApplied = errors.New("recharge task freeze not applied")

// SubmitGate 提交闸门：新提交开关与共享外呼额度。真实限流实现归 T12、装配归 T13；
// 端口缺失时调用方一律按关闭处理，拒绝新提交，不得默认放行。
type SubmitGate interface {
	// SubmissionAllowed 新提交开关是否开启。
	SubmissionAllowed() bool
	// TakeMerchantSlot 取一个共享外呼额度；(false, nil) 表示额度不足，任务保持排队。
	// egress 为出口商户标识，用于按出口归集额度。
	TakeMerchantSlot(ctx context.Context, egress string) (bool, error)
	// ReleaseMerchantSlot 归还占用的额度；未取到额度不得调用。
	ReleaseMerchantSlot(ctx context.Context)
}

// ExpiredPendingParent 一笔"订单侧已到期但仍是待支付"的充值父单，由承载它的任务定位。
// 只含定位所需主键：到期判定与取消后的资金 / 卡片处置都在订单侧既有关单路径内完成，
// 补偿扫描不复制任何业务规则（缺陷 37）。
type ExpiredPendingParent struct {
	// TaskID 是承载该父单的充值任务主键，仅用于主键游标分页。
	TaskID uint
	// ParentOrderID 是待取消的充值父单主键。
	ParentOrderID uint
	// ExpiresAt 是父单原定到期时间，供调用方判断是否真的到期。
	//
	// 到期判定放在调用方而不是 SQL 里：订单表的时间列在不同后端（SQLite 文本 /
	// PostgreSQL timestamptz）与不同写入路径（本地时区 / UTC）下表示不一致，
	// 用 SQL 比较会退化成字符串字典序比较而静默漏扫。存储层只做状态粗筛，
	// 到期与否则按 Go 时间比较，语义与后端无关（缺陷 37）。
	ExpiresAt time.Time
}

// AwaitingAuthOverdueTask 一笔已付款但满 3 小时仍等待授权的任务定位行；只含待办 / 告警
// 所需的受控字段（任务 / 父单主键、代次、父单不可变 paid_at），不带凭据、上游自由文本或
// 联系方式明文。
type AwaitingAuthOverdueTask struct {
	TaskID        uint
	ParentOrderID uint
	AttemptNo     int
	PaidAt        time.Time
}

// ReservedCard 提交边界读取的本单预留内部卡信息。
type ReservedCard struct {
	CardID  uint
	SKUID   uint
	CardKey string
	// PlanCode 是订单不可变快照（子单 sku_code）对应的套餐编码（plus / pro5 / pro20 / pro50），
	// 由卡来源适配器按保留前缀映射填入；用于受理时核对上游回执的 plan_type（缺陷 N04）。
	PlanCode string
}

// RechargeCardSource 提交边界读取预留内部卡的窄端口；适配器位于卡密模块装配层。
type RechargeCardSource interface {
	// ReservedRechargeCard 按子单读取预留内部卡；无预留卡或已核销返回零值 CardKey。
	ReservedRechargeCard(childID uint) (ReservedCard, error)
	// IsolateReservedCard 把本子单预留卡标记为风险隔离；不回池、不核销、不可分配。
	// 端口缺失或卡已不持有本子单时按未命中处理，调用方只告警不阻断冻结留证。
	IsolateReservedCard(childID, cardID uint) error
}

// AlertSink 充值异常告警出口；装配归 T13，未注入时仅保留本地证据。
// 测试通道（MOCK001）的拒绝/配额/账号核验异常复用本出口时，kind 与 detail
// 只允许受控事件名与 reason 令牌；不得传邮箱、卡密、令牌、API Key 或上游自由文本。
type AlertSink interface {
	AlertRecharge(kind string, taskID uint, attemptNo int, detail string)
}

// TaskListFilter 后台任务列表过滤与分页条件。空字段不过滤；时间为闭区间。
type TaskListFilter struct {
	// TenantID 站点租户；非空时强制按租户隔离，后台列表不得跨站点读取。
	TenantID    string
	Status      string
	Contact     string
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	// OverdueBefore 非空时只返回 awaiting_auth 且父单 paid_at <= OverdueBefore 的任务；
	// 按不可变 paid_at 计算，不读任务 updated_at。空值表示不启用超时过滤。
	OverdueBefore *time.Time
	Page          int
	PageSize      int
}

// ReceiptListFilter 后台收款行列表过滤与分页条件。空字段不过滤；时间为闭区间。
type ReceiptListFilter struct {
	Disposition string
	TradeNo     string
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	Page        int
	PageSize    int
}

// ErrInventoryProductInvalid 表示库存汇总请求的商品不存在或不是充值用途；
// 传输层映射为 400，避免用普通商品探测内部卡库存。
var ErrInventoryProductInvalid = errors.New("recharge inventory: product is not a recharge product")

// RechargeInventoryRow 是内部卡库存的只读汇总行：只有 SKU 标识与各状态计数，
// 不含码体、指纹、批次号或任何可用于换取商品的字段。
type RechargeInventoryRow struct {
	SKUID       uint   `json:"sku_id"`
	SKUCode     string `json:"sku_code"`
	Available   int64  `json:"available"`
	Reserved    int64  `json:"reserved"`
	Used        int64  `json:"used"`
	Quarantined int64  `json:"quarantined"`
}

// InventoryReader 汇总某充值商品的内部卡库存。商品不是充值用途时返回
// ErrInventoryProductInvalid；未实现该口的装配不注册后台汇总入口。
type InventoryReader interface {
	RechargeInventory(productID uint) ([]RechargeInventoryRow, error)
}

// ErrReservedCardQuarantined 表示子单的预留卡已被隔离：隔离卡不可外发、
// 也不可转普通可售，必须转人工处置（缺陷 N14）。与"无预留卡"必须区分，
// 否则隔离会被误报成库存缺失并触发无意义的重试。
var ErrReservedCardQuarantined = errors.New("gpt recharge: reserved card quarantined")

// 熔断信号类别：40022 / 40012 / 建单 5xx 各计连续次数；throttle_42902 是限流
// 独立计数，不进三类阈值判定。信号名只记类别与计数，绝不携带上游自由文本。
const (
	Signal40022         = "40022"
	Signal40012         = "40012"
	SignalUpstream5xx   = "upstream_5xx"
	SignalThrottle42902 = "throttle_42902"
)

// BreakerView 熔断只读状态快照；不含任何凭据、邮箱、卡密或上游自由文本。
type BreakerView struct {
	Open          bool           `json:"open"`
	Streak        map[string]int `json:"streak"`
	OpenedAt      string         `json:"opened_at,omitempty"`
	RecoveredAt   string         `json:"recovered_at,omitempty"`
	RecoveredBy   string         `json:"recovered_by,omitempty"`
	RecoverReason string         `json:"recover_reason,omitempty"`
	// UncertainAt / UncertainReason / UncertainClearedAt 记录最近一次「熔断写入结果
	// 不确定」事件的发生类别、时间与解除时间；仅审计留痕，不参与当前停售判读。
	UncertainAt        string `json:"uncertain_at,omitempty"`
	UncertainReason    string `json:"uncertain_reason,omitempty"`
	UncertainClearedAt string `json:"uncertain_cleared_at,omitempty"`
}

// BreakerSettingsStore 熔断状态持久化窄端口；实现为 settings 服务（经 bootstrap 适配），
// 熔断键不进通用设置注册表，不能被通用后台设置 API 直写放行。
type BreakerSettingsStore interface {
	GetByKey(key string) (jsonmap.JSON, error)
	Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error)
}

// BreakerGate 开售侧熔断判定闸门；熔断打开或状态不可用都拒绝新售。
type BreakerGate interface {
	Open(ctx context.Context) error
}

// SaleSwitchView 开售开关只读快照；不含凭据、邮箱、卡密或上游自由文本。
type SaleSwitchView struct {
	Enabled   bool   `json:"enabled"`
	Operator  string `json:"operator,omitempty"`
	Reason    string `json:"reason,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// SaleSwitchGate 显式开售开关判定闸门。开关默认关闭；缺行 / 坏数据 / 读取失败一律
// 返回不可用，销售闸门据此停售——不得把"读不到"当成"已开启"放行。
type SaleSwitchGate interface {
	SaleEnabled() (bool, error)
}
