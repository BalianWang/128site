package application

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/crypto"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

var (
	// ErrSubmitDisabled 提交开关关闭或闸门端口缺失，拒绝新提交。
	ErrSubmitDisabled = errors.New("recharge submit disabled")
	// ErrSubmitBusy 共享额度不足或闸门不可用，任务保持排队等待重试。
	ErrSubmitBusy = errors.New("recharge submit quota busy")
	// ErrSubmitNotReady 任务当前状态不可提交或不存在。
	ErrSubmitNotReady = errors.New("recharge submit not ready")
	// ErrSubmitConflict 并发领取竞争失败，另一 Worker 已领取当前代次。
	ErrSubmitConflict = errors.New("recharge submit conflict")
	// ErrStaleAttempt 携带的代次与当前代次不符；旧回包不得覆盖新代次。
	ErrStaleAttempt = errors.New("recharge stale attempt")
	// ErrSubmitInvalid 授权、卡、实收等前置事实不满足。
	ErrSubmitInvalid = errors.New("recharge submit invalid")
	// ErrSubmitSessionSourceMissing 会话路径任务未装配凭据端口；fail-closed，
	// 不得 panic、不得用空凭据提交上游。
	ErrSubmitSessionSourceMissing = errors.New("recharge submit session source missing")
)

// submitLeaseTTL 领取后执行租约；到期未决按未知请求转人工，不恢复 queued。
const submitLeaseTTL = 5 * time.Minute

// UnknownOutcomeReason 结局不明（超时 / 无响应 / 5xx / 429 / 领取后崩溃 / 租约过期）的
// 冻结原因：一律冻结转人工，不重发、不退款、不回池；后台按此原因检索待人工单量。
const UnknownOutcomeReason = "upstream_unknown"

// 结局不明冻结的告警名族；两条来源（建单失败分流 / 租约回收）共用同一冻结入口，
// 告警名由入口参数决定，不在各分支内硬编码。
const (
	// alertSubmitUnknown 建单外呼结局不明（超时 / 无响应 / 5xx / 429 / 未识别码）。
	alertSubmitUnknown = "submit_unknown"
	// alertSubmitUnknownResolved 领取后崩溃 / 租约过期的任务按未知请求处置。
	alertSubmitUnknownResolved = "submit_unknown_resolved"
)

// submitDeferDelay 领取前暂时失败的退避窗口。额度按滚动窗口发放，立刻重试没有意义；
// 但也不能拖到分钟级补偿扫描才恢复——短授权窗口可能就此错过（缺陷 38）。
const submitDeferDelay = 20 * time.Second

// SubmitOptions 提交编排服务的构造参数。
type SubmitOptions struct {
	Store    gptcontract.Store
	Merchant gptcontract.Merchant
	Gate     gptcontract.SubmitGate
	Cards    gptcontract.RechargeCardSource
	Alerts   gptcontract.AlertSink
	Reader   gptcontract.OrderSnapshotReader
	// Queue 查询任务入队端口；缺省时受理后只靠周期补偿扫描查询。
	Queue gptcontract.RechargeTaskQueue
	// Sessions 会话凭据端口；会话路径任务必填。未注入时会话路径 fail-closed，
	// legacy 授权路径不消费本端口。
	Sessions    gptcontract.SessionCredentialSource
	Breaker     *Breaker
	AESSecret   string
	IndexSecret string
	Secret      string
	Now         func() time.Time
}

// SubmitService 编排排队任务的上游建单领取、受理留证与不确定结果隔离。
// 事务内不访问上游；建单外呼在领取事务之后，受理回执在独立事务内落库。
type SubmitService struct {
	store       gptcontract.Store
	merchant    gptcontract.Merchant
	gate        gptcontract.SubmitGate
	cards       gptcontract.RechargeCardSource
	alerts      gptcontract.AlertSink
	reader      gptcontract.OrderSnapshotReader
	queue       gptcontract.RechargeTaskQueue
	sessions    gptcontract.SessionCredentialSource
	breaker     *Breaker
	now         func() time.Time
	aesKey      []byte
	indexSecret string
}

// NewSubmitService 构造提交编排服务；AESSecret 派生联系方式解密主密钥，
// IndexSecret 派生幂等键 / 联系索引摘要密钥；两者必须独立。
func NewSubmitService(opts SubmitOptions) *SubmitService {
	requireNonNil(opts.Store, "store")
	requireNonNil(opts.Merchant, "merchant")
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	aesSecret := strings.TrimSpace(firstNonEmpty(opts.AESSecret, opts.Secret))
	indexSecret := strings.TrimSpace(firstNonEmpty(opts.IndexSecret, opts.Secret))
	return &SubmitService{
		store:       opts.Store,
		merchant:    opts.Merchant,
		gate:        opts.Gate,
		cards:       opts.Cards,
		alerts:      opts.Alerts,
		reader:      opts.Reader,
		queue:       opts.Queue,
		sessions:    opts.Sessions,
		breaker:     opts.Breaker,
		now:         now,
		aesKey:      crypto.DeriveKey(aesSecret),
		indexSecret: indexSecret,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// authorizationGap 判断任务是否缺少可用的授权链路；返回空串表示授权完整。
// 领取前必须复核：授权属于"历史事实"，被转移 / 换号 / 过期后不得继续用于建单。
func authorizationGap(task *gptdomain.Task, now time.Time) string {
	switch {
	case task.TargetAccountID == nil || strings.TrimSpace(*task.TargetAccountID) == "":
		return "target_missing"
	case task.TargetEmailCiphertext == "":
		// 授权目标邮箱缺失：上游充值目标无从确定，绝不用买家联系方式顶替（缺陷 19）。
		return "target_missing"
	case task.GrantRefCiphertext == "":
		return "grant_missing"
	case task.GrantExpiresAt == nil:
		return "grant_missing"
	case !task.GrantExpiresAt.After(now):
		return "grant_expired"
	}
	return ""
}

// lookupSession 返回订单绑定的会话行；查询错误通过第二个返回值上抛，行缺失返回 nil。
func (s *SubmitService) lookupSession(task *gptdomain.Task) (*gptdomain.Session, error) {
	if task.ParentOrderID == nil {
		return nil, nil
	}
	return s.store.GetSessionByOrderID(*task.ParentOrderID)
}

// boundSession 返回任务绑定的会话行；无绑定、查询失败或行缺失时返回 nil。
// 链路归属以"订单是否绑定会话"为准：有绑定行走会话链路，否则走 legacy 授权链路。
func (s *SubmitService) boundSession(task *gptdomain.Task) *gptdomain.Session {
	session, err := s.lookupSession(task)
	if err != nil {
		return nil
	}
	return session
}

// availabilityGap 按链路复核提交前事实；返回空串表示可领取。
// legacy 链路复核授权引用 / 目标 / 有效期；会话链路复核绑定会话仍 attached 且未过期。
// 返回的原因标签均为受控码，不含会话原文与上游回显。
func (s *SubmitService) availabilityGap(task *gptdomain.Task, now time.Time) string {
	session, err := s.lookupSession(task)
	if err != nil {
		return "session_lookup_error"
	}
	if session != nil {
		if s.sessions == nil {
			return "session_source_missing"
		}
		if session.State != gptdomain.SessionAttached {
			return "session_unavailable"
		}
		if !session.ExpiresAt.After(now) {
			return "session_expired"
		}
		return ""
	}
	return authorizationGap(task, now)
}

// guardAvailability 提交前事实闸门：不可用时按原因分流——端口缺失 / 读取失败 fail-closed，
// 其余事实受控退回待授权并推进代次。返回 nil 表示可继续领取。
func (s *SubmitService) guardAvailability(task *gptdomain.Task, now time.Time) error {
	reason := s.availabilityGap(task, now)
	if reason == "" {
		return nil
	}
	switch reason {
	case "session_source_missing":
		return ErrSubmitSessionSourceMissing
	case "session_lookup_error":
		return ErrSubmitInvalid
	}
	return s.requeueAuthorization(task, reason, now)
}

// deferPreClaim 记录"领取前暂时失败"：只把下次动作时间推后，任务保持排队、版本与状态
// 一律不动，也不消耗额度。
//
// 这一步是缺陷 38 的核心：建单任务禁自动重试，消息以错误结束会被 Asynq 直接归档，而归档
// 条目的任务 ID 仍然存在，后续补投同一代次的固定 ID 会持续拿到 ID 冲突、永远进不了队列，
// 任务于是再也领不到（叠加短授权窗口就是"付了钱不建单"）。所以暂时不可领既要有下次时间，
// 也不能让调用方把消息当成失败处理。
func (s *SubmitService) deferPreClaim(task *gptdomain.Task, now time.Time, reason string) {
	if task == nil {
		return
	}
	ok, err := s.store.ScheduleNextAction(task.ID, task.Version, now.Add(submitDeferDelay), now)
	if err != nil {
		s.alert("submit_defer_failed", task.ID, task.AttemptNo, reason+":write_error")
		return
	}
	if !ok {
		// 版本 / 状态 CAS 未命中：任务已被并发推进（领取、冻结、换号），本次投递本就作废，
		// 不需要写调度；但如果每次都静默，调度长期不生效也看不出来，因此单独留信号。
		s.alert("submit_defer_skipped", task.ID, task.AttemptNo, reason+":cas_miss")
	}
}

// requeueAuthorization 把授权链路已失效的排队任务受控退回待授权：推进版本与代次，
// 让买家重新授权后可重试；CAS 未命中说明任务已被别处推进，本次投递作废。
func (s *SubmitService) requeueAuthorization(task *gptdomain.Task, reason string, now time.Time) error {
	requeued, err := s.store.RequeueForAuthorization(task.ID, task.Version, task.AttemptNo, reason, now)
	if err != nil {
		return ErrSubmitNotReady
	}
	if !requeued {
		// 退回 CAS 未命中：任务已被别处推进（换号 / 冻结 / 状态变化），本次投递作废。
		return ErrStaleAttempt
	}
	s.alert("requeue_authorization", task.ID, task.AttemptNo, reason)
	return ErrSubmitInvalid
}

// releaseExpiredClaim 用本次领取代次撤销"领取后才发现授权已过期"的提交，把任务退回
// 待授权（推进版本与代次、清空在途授权材料与幂等键），使本次领取彻底作废。
// CAS 未命中说明任务已被并发推进（例如受理回包已落库）：此时不改写、不撤销，按冲突返回。
func (s *SubmitService) releaseExpiredClaim(task *gptdomain.Task, reason string) error {
	now := s.now()
	released, err := s.store.ReleaseSubmitForExpiredGrant(task.ID, task.Version+1, task.AttemptNo, reason, now)
	if err != nil {
		return ErrSubmitNotReady
	}
	if !released {
		return ErrSubmitConflict
	}
	s.alert("requeue_authorization", task.ID, task.AttemptNo, "grant_expired_after_claim:"+reason)
	return ErrSubmitInvalid
}

// Submit 领取一个排队任务并向上游建单。同代次仅一个 Worker 领取成功；
// 外呼失败、无受理 UUID 或结果不确定一律转人工留证，绝不重放建单。
func (s *SubmitService) Submit(ctx context.Context, taskID uint, attempt uint64) error {
	now := s.now()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return ErrSubmitNotReady
	}
	if task == nil {
		return ErrSubmitNotReady
	}

	// 代次复核：旧进程的迟到投递不得作用于当前代次。
	if uint64(task.AttemptNo) != attempt {
		return ErrStaleAttempt
	}
	if task.Status != gptdomain.StatusQueued || task.FrozenReason != "" {
		return ErrSubmitNotReady
	}
	// 闸门先于外呼：缺实现即拒，不得默认放行。放在任务复核之后，是为了让"暂时
	// 不可领"能写回具体任务的下次动作时间（只知道任务 ID 不知道版本，写不了 CAS）。
	if s.gate == nil || !s.gate.SubmissionAllowed() {
		s.deferPreClaim(task, now, "submit_disabled")
		return ErrSubmitDisabled
	}
	// 父单校验先于取槽：没有归属订单的任务无法解析 SKU / 通道，也不应消耗商户槽。
	if task.ParentOrderID == nil {
		return ErrSubmitInvalid
	}
	// 取槽前一次性解析路由通道（MOCK001 走 mock 槽与 mock 熔断；其余真实档走真实
	// 槽 / 真实熔断）。快照读取失败按 unknown 受控告警并 fail-closed 返回：不取槽、
	// 不写任何熔断计数，避免故障订单误触真实限额或真实熔断。
	channel, snapshot, err := resolveTaskChannel(s.reader, task.ParentOrderID, "")
	if err != nil {
		s.alert(alertTaskChannelUnavailable, task.ID, task.AttemptNo,
			"channel=unknown;reason=order_snapshot_unavailable")
		return ErrSubmitInvalid
	}
	// 真实开售熔断只拦截真实通道；mock 通道的连续故障写独立键，且 mock 下单另有
	// 测试通道就绪 / 账号 / 配额门禁，不被真实熔断状态连带停售（设计 §4.7）。
	if channel == gptcontract.ChannelReal && s.breaker != nil {
		if openErr := s.breaker.Open(ctx); errors.Is(openErr, ErrSaleBreakerOpen) || errors.Is(openErr, ErrSaleBreakerUnavailable) {
			s.deferPreClaim(task, now, "breaker_blocked")
			return ErrSubmitDisabled
		}
	}
	slot, err := s.gate.TakeMerchantSlot(ctx, merchantEgress(channel, task.MerchantID))
	if err != nil {
		s.deferPreClaim(task, now, "submit_quota_unavailable")
		return ErrSubmitBusy
	}
	if !slot {
		s.deferPreClaim(task, now, "submit_quota_exhausted")
		return ErrSubmitBusy
	}
	defer s.gate.ReleaseMerchantSlot(ctx)
	// 授权 / 会话链路不完整（目标被清空 / 授权引用被清空 / 授权过期，或会话缺失 / 过期）：
	// 多数来自找回转移、安全换号或会话 TTL 到期，受控退回待授权并推进代次，让买家重新
	// 授权 / 补交；否则任务会永远停在 queued 被反复重试，自动推进彻底停摆（缺陷 07）。
	if err := s.guardAvailability(task, now); err != nil {
		return err
	}
	if err := s.requireAttributed(*task.ParentOrderID, snapshot); err != nil {
		return err
	}
	card, err := s.reservedCard(task.ChildOrderID)
	if err != nil {
		// 卡被隔离是待人工处置的事实，必须保留根因（否则派单侧只看到笼统的
		// "提交无效"，运维无法判断该走人工还是查库存，缺陷 N14）。
		if errors.Is(err, gptcontract.ErrReservedCardQuarantined) {
			return err
		}
		return ErrSubmitInvalid
	}
	if card.CardKey == "" {
		return ErrSubmitInvalid
	}

	// 取额度与读卡都是真实 I/O，可能就此跨过授权 / 会话过期点（第三轮复核 R02 / 缺陷 N08
	// 残留）。事实有效性必须与"领取"用同一个当下时刻判定：进入函数时的时间只够做
	// 早退，不能拿来当领取 CAS 与租约的基准，否则过期授权照样被领取并拿去外呼。
	// 刷新后重新复核，不可用即受控退回待授权（推进代次、可重试），绝不外呼。
	now = s.now()
	if err := s.guardAvailability(task, now); err != nil {
		return err
	}

	// 每代一次幂等键；先持久化领取意图，再事务外建单。
	idemKey := s.idempotencyKey(task)
	leaseAt := now.Add(submitLeaseTTL)
	claimed, err := s.store.ClaimSubmit(task.ID, task.Version, task.AttemptNo, idemKey, leaseAt, now)
	if err != nil {
		return err
	}
	if !claimed {
		return ErrSubmitConflict
	}

	// 领取本身是一次数据库事务（真实 I/O），时钟可能就在它内部越过授权 / 会话过期点，
	// 而此前所有复核都发生在领取之前。外呼前最后一道闸门固定在这里——用**当前时钟**重核事实，
	// 不成立就用本次领取得到的版本 / 代次 CAS 撤销领取、退回待授权，绝不外呼（缺陷 N08 / S02）。
	// 撤销只在 Create 之前发生；已经外发的调用结果不明时只按原单查证，不撤销、不重放。
	if reason := s.availabilityGap(task, s.now()); reason != "" {
		return s.releaseExpiredClaim(task, reason)
	}

	// 充值目标与凭据按链路取数：legacy 用已核验授权目标邮箱；会话链路在本调用栈内解密
	// 会话凭据，明文只留局部变量，不写日志 / 事件 / 错误串。联系方式仅用于找回与售后（缺陷 19）。
	var email, accountID, accessToken, sessionToken string
	var sessionID uint
	session := s.boundSession(task)
	if session == nil {
		decrypted, err := s.decryptTargetEmail(task)
		if err != nil {
			s.markManualReview(task.ID, task.Version+1, task.AttemptNo, "target_email_decrypt_failed", "", gptdomain.FailureEvidence{}, now)
			return ErrSubmitInvalid
		}
		email = decrypted
		accountID = strings.TrimSpace(*task.TargetAccountID)
	} else {
		cred, id, err := s.sessions.LoadForSubmit(ctx, *task.ParentOrderID)
		if err != nil {
			s.markManualReview(task.ID, task.Version+1, task.AttemptNo, "session_credential_unavailable", "", gptdomain.FailureEvidence{}, now)
			return ErrSubmitInvalid
		}
		email = strings.TrimSpace(cred.Email)
		accountID = strings.TrimSpace(cred.AccountID)
		accessToken = cred.AccessToken
		sessionToken = cred.SessionToken
		sessionID = id
	}
	input := gptcontract.CreateInput{
		MerchantID:     strings.TrimSpace(merchantID(task.MerchantID)),
		IdempotencyKey: idemKey,
		CardKey:        card.CardKey,
		Email:          email,
		AccountID:      accountID,
		AccessToken:    accessToken,
		SessionToken:   sessionToken,
	}

	accepted, err := s.merchant.Create(ctx, input)
	if err != nil {
		breakerErr := s.handleCreateFailure(ctx, task, card, err, now, channel)
		if breakerErr != nil {
			return breakerErr
		}
		return err
	}
	if accepted.UpstreamUUID == "" {
		s.markManualReview(task.ID, task.Version+1, task.AttemptNo, "submit_missing_uuid", "", gptdomain.FailureEvidence{}, now)
		s.alert("submit_missing_uuid", task.ID, task.AttemptNo, "accepted without upstream uuid")
		return ErrSubmitInvalid
	}
	// 受理归属证据：上游回执必须能证明"受理的是这张卡、这个目标、这个套餐、这一代次"。
	// 不可证明一律冻结待核，不把不可信 UUID 当中可核销事实（缺陷 15）。
	attribution, reason := buildAttribution(task, card, email, accepted)
	if reason != "" {
		// 上游确实建了单（回包带 upstream_uuid），只是证明不了它属于本单。冻结之前先把
		// 这个单号落成证据：不落证的话本代次 upstream_uuid 永远为空、后台只读补查会被
		// 判"无原请求"直接拒绝，运营只能靠人工猜（缺陷 N08 残留）。
		s.recordAcceptedEvidence(task.ID, task.AttemptNo, reason, accepted.UpstreamUUID, now)
		s.markManualReview(task.ID, task.Version+1, task.AttemptNo, reason, accepted.UpstreamUUID, gptdomain.FailureEvidence{}, now)
		s.alert("submit_attribution_mismatch", task.ID, task.AttemptNo, reason)
		return ErrSubmitInvalid
	}

	recorded, err := s.store.RecordAccepted(task.ID, task.Version+1, accepted, attribution, now)
	if err != nil {
		return err
	}
	if !recorded {
		// 代次已被推进：迟到受理回包不得覆盖当前事实，留证冻结并告警。
		_, _ = s.store.FreezeLateEvidence(task.ID, task.AttemptNo, "accepted_stale_generation", accepted.UpstreamUUID, now)
		s.alert("accepted_stale_generation", task.ID, task.AttemptNo, accepted.UpstreamUUID)
		return nil
	}
	// 受理成功（submit_accepted 口径）是唯一清零连续计数的事实：一次受理成功同时清零
	// 三类信号与限流计数；查询 / 对账 / 复审 / 退款成功都不写熔断状态。
	if s.breaker != nil {
		if err := s.breaker.ClearAllStreaksFor(channel); err != nil {
			// 受理事实已落库：计数清理写失败不回滚受理，仅按不可用告警，等待人工核查。
			s.alert("breaker_unavailable", task.ID, task.AttemptNo,
				"channel="+string(channel)+";clear streaks write failed")
		}
	}
	logger.Infow(eventSubmitAccepted,
		"task_id", task.ID,
		"attempt_no", task.AttemptNo,
		"channel", string(channel),
		"upstream_uuid", accepted.UpstreamUUID)
	// 受理已落库（明确结局）：擦除会话凭据本体（consumed）。擦除幂等，已擦除行 no-op；
	// 失败只告警，不回滚受理事实。legacy 授权路径无会话行，不消费本端口。
	if session != nil && s.sessions != nil {
		if err := s.sessions.EraseAfterSubmit(ctx, sessionID, gptdomain.EraseReasonConsumed); err != nil {
			s.alert("session_erase_failed", task.ID, task.AttemptNo, "erase after accepted failed")
		} else {
			logger.Infow(eventSessionConsumed,
				"session_id", sessionID,
				"order_id", orderIDOf(task))
		}
	}
	// 受理后立即排一次查询：上游从建单到进入可查询态有间隔，独立查询任务能在退避窗口内
	// 拿到结果，不必等分钟级扫描——短授权窗口下扫描可能已经错过（缺陷 38）。投递失败只
	// 告警：受理事实已落库，补偿扫描仍会按 due 条件把该任务查起来。
	if s.queue != nil {
		if err := s.queue.EnqueueQuery(task.ID, task.AttemptNo, queryInitialDelay); err != nil {
			// 队列错误原文可能带上游连接串细节，告警只留安全描述（缺陷 28 口径）。
			s.alert("enqueue_query_failed", task.ID, task.AttemptNo, "query task enqueue failed")
		}
	}
	return nil
}

// handleCreateFailure 按上游失败分类分流建单失败：
//   - 明确失败：落安全证据、CAS 转 manual_review，并按六行规则保持预占或隔离；
//   - 结果不明（超时 / 无响应 / 5xx / 未识别码）：冻结转人工，保持占用并擦除凭据。
//
// 履约侧不产生 refund_pending、不自动换卡；卡的释放只能由订单结束事务按未耗证据独立判断。
func (s *SubmitService) handleCreateFailure(ctx context.Context, task *gptdomain.Task, card gptcontract.ReservedCard, err error, now time.Time, channel gptcontract.Channel) error {
	var failure *gptcontract.MerchantFailure
	class := gptdomain.FailureUnknown
	if errors.As(err, &failure) {
		class = gptdomain.ClassifyUpstreamFailure(failure.HTTPStatus, failure.Code)
	}
	// 熔断信号只在提交链路记录：40022 / 40012 / 5xx 各计连续次数，42902 走独立限流计数。
	// 查询、对账、复审、退款等路径一律不写熔断状态。
	var breakerErr error
	if signal := BreakerSignalFromFailure(failure); signal != "" && s.breaker != nil {
		// 按任务通道写独立熔断行：mock 失败只增 mock 计数，真实失败才动真实键。
		// ClearStreakFor 作为按通道的单信号清理 API 已提供；当前受理成功路径只执行
		// 全量清零 ClearAllStreaksFor(channel)，尚无单信号清零的运行时触发点。
		if tripErr := s.breaker.TripFor(channel, signal); tripErr != nil {
			// 熔断写结果不确定：下方失败证据与人工待办照常落地，错误向上传播按不可用处置，
			// 不得把旧行可读当作未熔断放行。
			breakerErr = tripErr
		}
	}
	safeDetail := truncate(gptcontract.SafeErrorDetail(err), 250)
	alertDetail := truncate(gptcontract.SafeErrorDetail(err), 200)
	if class == gptdomain.FailureUnknown {
		// 结果不确定：不重放，按原请求留证转人工。留证与告警只写安全描述——上游原文可能
		// 回显卡密或目标邮箱，绝不落库、不落日志（缺陷 28）。凭据本体一并清零：人工后续
		// 核查 / 补查都不需要会话凭据（设计 §7.4）。冻结编排与租约回收共用同一入口。
		subReason := "submit_unknown"
		marked, err := s.freezeUnknownOutcome(ctx, task, task.Version+1, subReason, unknownEvidence(subReason, safeDetail), alertSubmitUnknown, alertDetail, now)
		if err != nil || !marked {
			s.alert("manual_review_failed", task.ID, task.AttemptNo, UnknownOutcomeReason)
			return breakerErr
		}
		logger.Infow(eventSubmitUnknown,
			"task_id", task.ID,
			"attempt_no", task.AttemptNo,
			"reason", UnknownOutcomeReason)
		return breakerErr
	}
	reason := "failure_" + string(class)
	// 原始 HTTP 状态与业务码随冻结事件结构化留存：供退款裁决与未耗证明做机器判定，
	// 不解析自由文本；failure 为 nil 时证据字段保持零值。
	evidence := gptdomain.FailureEvidence{AttemptNo: task.AttemptNo}
	if failure != nil {
		evidence.HTTPStatus = failure.HTTPStatus
		evidence.Code = failure.Code
	}
	s.markManualReview(task.ID, task.Version+1, task.AttemptNo, reason, safeDetail, evidence, now)
	logger.Infow(eventSubmitDefiniteFailure,
		"task_id", task.ID,
		"code", failureCode(failure),
		"class", string(class),
		"disposition", string(class.Disposition()))
	if class.CardRule() == gptdomain.CardIsolate {
		s.isolateReservedCard(task, card)
	}
	// 明确失败（人工复核）是确定结局：失败证据落库后即时擦除绑定会话凭据本体，原因记
	// manual_review（与查询侧转人工口径一致；consumed 仅表示已提交上游，不用于此分支）。
	// 擦除是尽力而为：失败只告警，不回滚已落的失败事实；无绑定会话（legacy 授权路径）为 no-op。
	s.eraseDefiniteFailureSession(ctx, task)
	s.alert("failure_"+string(class), task.ID, task.AttemptNo, alertDetail)
	return breakerErr
}

// failureCode 取上游受控业务码；失败未携带 MerchantFailure 时落 0，不推断、不拼原文。
func failureCode(failure *gptcontract.MerchantFailure) int {
	if failure == nil {
		return 0
	}
	return failure.Code
}

// isolateReservedCard 把本子单预留卡标记为风险隔离；端口缺失或卡已不持有本子单时
// 只告警，不阻断失败留证（冻结事实已落库，卡隔离由人工跟进）。
func (s *SubmitService) isolateReservedCard(task *gptdomain.Task, card gptcontract.ReservedCard) {
	if s.cards == nil || card.CardID == 0 || task.ChildOrderID == 0 {
		return
	}
	if err := s.cards.IsolateReservedCard(task.ChildOrderID, card.CardID); err != nil {
		s.alert("card_isolate_failed", task.ID, task.AttemptNo, "reserved card quarantine failed")
	}
}

// ResolveUnknown 把领取后崩溃、租约过期或结果不确定的任务转入人工核查；
// 只按原代次核实，不恢复 queued、不重发建单、不退款、不回池。本函数只保留独有的
// 前置代次 / 状态校验，冻结编排走共享入口 freezeUnknownOutcome。
func (s *SubmitService) ResolveUnknown(ctx context.Context, taskID uint, attempt uint64, reason string) error {
	now := s.now()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return ErrSubmitNotReady
	}
	if task == nil {
		return ErrSubmitNotReady
	}
	if uint64(task.AttemptNo) != attempt {
		return ErrStaleAttempt
	}
	if task.Status != gptdomain.StatusSubmitting {
		return ErrSubmitNotReady
	}
	subReason := strings.TrimSpace(reason)
	if subReason == "" {
		subReason = "unknown_attempt"
	}
	marked, err := s.freezeUnknownOutcome(ctx, task, task.Version, subReason, unknownEvidence(subReason, ""), alertSubmitUnknownResolved, subReason, now)
	if err != nil {
		return err
	}
	if !marked {
		return ErrSubmitConflict
	}
	return nil
}

// freezeUnknownOutcome 是结局不明冻结转人工的唯一编排入口：CAS submitting→manual_review
// （frozen_reason=UnknownOutcomeReason）→ 写证据 → 擦除绑定会话凭据 → 告警。建单失败分流
// 与租约回收复用同一口径，不重发、不退款、不回池。
//
// expectedVersion 为 CAS 期望版本：建单失败分流的任务是领取后内存快照（版本 +1），
// 租约回收的任务是仓储新鲜读取（当前版本），由调用方传入。subReason 为受控子因
// （submit_unknown / lease_expired / unknown_attempt）；evidence 为脱敏证据串；
// alertKind 取告警常量族；alertDetail 为告警明细；now 由调用方取当下时钟。
// 返回 CAS 结果：marked=false 表示版本 / 状态已被并发推进，仓储错误经 err 上抛，
// 由调用方按各自语义处理（ResolveUnknown 上抛 ErrSubmitConflict，失败分流尽力而为吞掉）。
func (s *SubmitService) freezeUnknownOutcome(ctx context.Context, task *gptdomain.Task, expectedVersion uint64, subReason, evidence, alertKind, alertDetail string, now time.Time) (bool, error) {
	marked, err := s.store.MarkManualReview(task.ID, expectedVersion, task.AttemptNo, UnknownOutcomeReason, evidence, gptdomain.FailureEvidence{}, now)
	if err != nil {
		return false, err
	}
	if !marked {
		return false, nil
	}
	logManualReviewEntered(task.ID, task.AttemptNo, UnknownOutcomeReason)
	s.eraseUnknownSession(ctx, task)
	s.alert(alertKind, task.ID, task.AttemptNo, alertDetail)
	return true, nil
}

// unknownEvidence 统一未知冻结的证据串口径：首段固定带 sub_reason，脱敏描述作为次段，
// 两条来源（建单失败 / 租约回收）共用同一格式。
func unknownEvidence(subReason, safeDetail string) string {
	evidence := "sub_reason=" + subReason
	if detail := strings.TrimSpace(safeDetail); detail != "" {
		evidence += ";detail=" + truncate(detail, 200)
	}
	return evidence
}

// eraseUnknownSession 结局不明时善后擦除绑定会话凭据本体：密文清零、erase_reason=manual_review。
// 凭据本体不进人工留证——人工后续核查与补查都不需要凭据（设计 §7.4）。擦除是尽力而为：
// 失败只告警，不回滚冻结事实；无绑定会话（legacy 授权路径）为 no-op。
func (s *SubmitService) eraseUnknownSession(ctx context.Context, task *gptdomain.Task) {
	if task == nil {
		return
	}
	session, err := s.lookupSession(task)
	if err != nil {
		s.alert("session_erase_failed", task.ID, task.AttemptNo, "unknown session lookup failed")
		return
	}
	if session == nil {
		return
	}
	if s.sessions != nil {
		if err := s.sessions.EraseAfterSubmit(ctx, session.ID, gptdomain.EraseReasonManualReview); err != nil {
			s.alert("session_erase_failed", task.ID, task.AttemptNo, "erase after unknown failed")
		} else {
			logger.Infow(eventSessionErased,
				"session_id", session.ID,
				"order_id", orderIDOf(task),
				"reason", gptdomain.EraseReasonManualReview)
		}
		return
	}
	if _, err := s.store.EraseSessionByOrderID(orderIDOf(task), gptdomain.EraseReasonManualReview, s.now()); err != nil {
		s.alert("session_erase_failed", task.ID, task.AttemptNo, "erase after unknown failed")
	} else {
		logger.Infow(eventSessionErased,
			"session_id", session.ID,
			"order_id", orderIDOf(task),
			"reason", gptdomain.EraseReasonManualReview)
	}
}

// eraseDefiniteFailureSession 明确失败（人工复核）结局落库后，按父单 ID 善后擦除绑定会话
// 凭据本体：密文清零、erase_reason=manual_review。凭据本体不进人工留证——人工后续核查与
// 补查都不需要凭据（设计 §7.4）。擦除是尽力而为：失败只告警，不回滚失败事实；无绑定
// 会话（legacy 授权路径）为 no-op。
func (s *SubmitService) eraseDefiniteFailureSession(ctx context.Context, task *gptdomain.Task) {
	if task == nil {
		return
	}
	session, err := s.lookupSession(task)
	if err != nil {
		s.alert("session_erase_failed", task.ID, task.AttemptNo, "definite failure session lookup failed")
		return
	}
	if session == nil {
		return
	}
	if s.sessions != nil {
		if err := s.sessions.EraseAfterSubmit(ctx, session.ID, gptdomain.EraseReasonManualReview); err != nil {
			s.alert("session_erase_failed", task.ID, task.AttemptNo, "erase after definite failure failed")
		} else {
			logger.Infow(eventSessionErased,
				"session_id", session.ID,
				"order_id", orderIDOf(task),
				"reason", gptdomain.EraseReasonManualReview)
		}
		return
	}
	if _, err := s.store.EraseSessionByOrderID(orderIDOf(task), gptdomain.EraseReasonManualReview, s.now()); err != nil {
		s.alert("session_erase_failed", task.ID, task.AttemptNo, "erase after definite failure failed")
	} else {
		logger.Infow(eventSessionErased,
			"session_id", session.ID,
			"order_id", orderIDOf(task),
			"reason", gptdomain.EraseReasonManualReview)
	}
}

// RecordLateEvidence 登记旧代次迟到结果的脱敏证据并冻结任务；
// 不覆盖当前代次、UUID 与状态事实。当前代次回执不走本路径。
func (s *SubmitService) RecordLateEvidence(_ context.Context, taskID uint, attemptNo int, reason, evidenceRef string) error {
	now := s.now()
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return ErrSubmitNotReady
	}
	if task == nil {
		return ErrSubmitNotReady
	}
	if task.AttemptNo == attemptNo {
		return ErrSubmitConflict
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "late_evidence"
	}
	// 证据事件先落库；冻结为尽力而为，CAS 未命中不影响留痕，也不覆盖当前事实。
	_, err = s.store.FreezeLateEvidence(task.ID, attemptNo, reason, truncate(evidenceRef, 250), now)
	if err != nil {
		return err
	}
	s.alert("late_generation_evidence", task.ID, attemptNo, truncate(evidenceRef, 200))
	return nil
}

// requireAttributed 校验父单归属与业务类型。订单快照已在取槽前由
// resolveTaskChannel 读取一次并复用（snapshot），这里不再重复调用读取端口；
// 归属收据仍在本阶段查询（与历史顺序一致）。
func (s *SubmitService) requireAttributed(parentOrderID uint, snapshot gptcontract.OrderSnapshot) error {
	if s.reader == nil {
		return ErrSubmitInvalid
	}
	receipt, err := s.store.GetAttributedReceipt(parentOrderID)
	if err != nil || receipt == nil {
		return ErrSubmitInvalid
	}
	if snapshot.BizType != constants.FulfillmentTypeGPTRecharge {
		return ErrSubmitInvalid
	}
	return nil
}

func (s *SubmitService) reservedCard(childID uint) (gptcontract.ReservedCard, error) {
	if s.cards == nil {
		return gptcontract.ReservedCard{}, ErrSubmitInvalid
	}
	card, err := s.cards.ReservedRechargeCard(childID)
	if err != nil {
		return gptcontract.ReservedCard{}, err
	}
	return card, nil
}

// expectedRechargeOrderType 是本系统建单使用的上游模式：始终以内部 CDK 建单。
const expectedRechargeOrderType = "card_key"

// buildAttribution 用受理回执与本端事实构造不可逆归属快照；返回非空原因表示
// 证据不足或不一致，调用方必须冻结待核（不得继续核销）。
func buildAttribution(
	task *gptdomain.Task,
	card gptcontract.ReservedCard,
	email string,
	accepted gptcontract.Accepted,
) (gptcontract.Attribution, string) {
	orderType := strings.ToLower(strings.TrimSpace(accepted.OrderType))
	if orderType == "" {
		return gptcontract.Attribution{}, "accepted_order_type_missing"
	}
	if orderType != expectedRechargeOrderType {
		// 订单类型是上游自由文本：不匹配时只记录受控码，原文不进事件 / 告警（缺陷 N18）。
		return gptcontract.Attribution{}, "accepted_order_type_mismatch:" + gptcontract.UpstreamEnumToken(
			orderType, []string{expectedRechargeOrderType}, gptcontract.UpstreamTokenUnrecognized)
	}
	planType := strings.ToLower(strings.TrimSpace(accepted.PlanType))
	if planType == "" {
		return gptcontract.Attribution{}, "accepted_plan_type_missing"
	}
	// 回执必须能证明"受理的是这张卡"：上游 card_key 模式下 data.card_key 会原样回显本次
	// 使用的 CDK（merchant-api.md「下单」段）。不回显或回显别的卡，都说明上游受理的不是
	// 本单预留卡，按证据不足冻结待核，不拿不可信受理当履约依据（缺陷 N04）。
	localCard := gptcontract.EvidenceFingerprint(card.CardKey)
	if localCard == "" {
		return gptcontract.Attribution{}, "local_card_missing"
	}
	reportedCard := gptcontract.EvidenceFingerprint(accepted.CardKey)
	if reportedCard == "" {
		return gptcontract.Attribution{}, "accepted_card_missing"
	}
	if reportedCard != localCard {
		return gptcontract.Attribution{}, "accepted_card_mismatch"
	}
	// 套餐：本单套餐来自订单不可变快照（子单 sku_code → 保留前缀），回执 plan_type 必须
	// 与之一致，否则就是拿另一档套餐的受理结果给本单履约。
	localPlan := strings.ToLower(strings.TrimSpace(card.PlanCode))
	if localPlan == "" {
		// 适配器会按订单不可变快照填 PlanCode；缺失时回落到可信卡体的保留前缀推导，
		// 两者都证明不了套餐就冻结（不猜、不放行）。
		localPlan = gptcontract.PlanCodeFromCardKey(card.CardKey)
	}
	if localPlan == "" {
		return gptcontract.Attribution{}, "local_plan_missing"
	}
	if planType != localPlan {
		// 套餐类型同样来自上游回执：不匹配时只记录受控码（缺陷 N18 / 复审 O1）。
		return gptcontract.Attribution{}, "accepted_plan_type_mismatch:" + gptcontract.UpstreamEnumToken(
			planType, []string{localPlan}, gptcontract.UpstreamTokenUnrecognized)
	}
	cardDigest := localCard
	emailDigest := gptcontract.EvidenceFingerprint(email)
	if emailDigest == "" {
		return gptcontract.Attribution{}, "accepted_email_missing"
	}
	// 回执邮箱可缺省（本端已知下单邮箱），但一旦回传就必须与本端一致。
	if reported := gptcontract.EvidenceFingerprint(accepted.Email); reported != "" && reported != emailDigest {
		return gptcontract.Attribution{}, "accepted_email_mismatch"
	}
	return gptcontract.Attribution{
		OrderType:   orderType,
		PlanType:    planType,
		CardDigest:  cardDigest,
		EmailDigest: emailDigest,
		AttemptNo:   task.AttemptNo,
	}, ""
}

// decryptTargetEmail 解密已核验的授权目标邮箱；缺失视为授权链不完整，fail-closed。
func (s *SubmitService) decryptTargetEmail(task *gptdomain.Task) (string, error) {
	if task == nil || task.TargetEmailCiphertext == "" {
		return "", ErrSubmitInvalid
	}
	email, err := crypto.Decrypt(s.aesKey, task.TargetEmailCiphertext)
	if err != nil {
		return "", err
	}
	return ContactNormalize(email), nil
}

func (s *SubmitService) decryptContact(task *gptdomain.Task) (string, error) {
	if task.ContactCiphertext == "" {
		return "", ErrSubmitInvalid
	}
	contact, err := crypto.Decrypt(s.aesKey, task.ContactCiphertext)
	if err != nil {
		return "", err
	}
	return ContactNormalize(contact), nil
}

func (s *SubmitService) markManualReview(id uint, expectedVersion uint64, attemptNo int, reason, evidenceRef string, failure gptdomain.FailureEvidence, now time.Time) {
	marked, err := s.store.MarkManualReview(id, expectedVersion, attemptNo, reason, evidenceRef, failure, now)
	if err != nil || !marked {
		s.alert("manual_review_failed", id, attemptNo, reason)
		return
	}
	logManualReviewEntered(id, attemptNo, reason)
}

// recordAcceptedEvidence 先落受理引用证据再冻结：顺序上先落证，冻结 CAS 未命中（并发
// 推进）也不会丢掉上游单号这个资产。证据写入失败只告警，不阻断冻结。
func (s *SubmitService) recordAcceptedEvidence(id uint, attemptNo int, reason, upstreamUUID string, now time.Time) {
	if strings.TrimSpace(upstreamUUID) == "" {
		return
	}
	if _, err := s.store.RecordAcceptedEvidence(id, attemptNo, reason, upstreamUUID, now); err != nil {
		s.alert("accepted_evidence_failed", id, attemptNo, reason)
	}
}

func (s *SubmitService) alert(kind string, taskID uint, attemptNo int, detail string) {
	if s.alerts == nil {
		return
	}
	s.alerts.AlertRecharge(kind, taskID, attemptNo, truncate(detail, 200))
}

// idempotencyKey 按租户 + 订单 + 代次派生每代一次幂等键；同 (tenant, order, attempt)
// 稳定，attempt+1 变化。域分离：派生密钥与联系索引 / 会话摘要互不可比。
// 口径：hex(HMAC-SHA256(key=sha256(indexSecret+"|idempotency"),
// msg=tenantID+"|"+orderID+"|"+attemptNo))，64 字符。
func (s *SubmitService) idempotencyKey(task *gptdomain.Task) string {
	sum := sha256.Sum256([]byte(s.indexSecret + "|idempotency"))
	mac := hmac.New(sha256.New, sum[:])
	orderID := uint(0)
	if task.ParentOrderID != nil {
		orderID = *task.ParentOrderID
	}
	fmt.Fprintf(mac, "%s|%d|%d", strings.TrimSpace(task.TenantID), orderID, task.AttemptNo)
	return hex.EncodeToString(mac.Sum(nil))
}

func merchantID(id *uint) string {
	if id == nil {
		return ""
	}
	return fmt.Sprintf("%d", *id)
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
