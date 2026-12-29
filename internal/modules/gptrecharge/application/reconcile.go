package application

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

var (
	// ErrSaleDisabled 充值收款开关 / 队列配置关闭，拒绝新收款与发起支付。
	ErrSaleDisabled = errors.New("recharge sale disabled")
	// ErrSaleNotReady 队列启用但 Worker / 调度器 / 心跳未就绪，拒绝新收款。
	ErrSaleNotReady = errors.New("recharge worker not ready")
	// ErrSaleStale 共享心跳超过 3 个周期未刷新，判定 Worker 失活，拒绝新收款。
	ErrSaleStale = errors.New("recharge worker heartbeat stale")
	// ErrSaleAuthorizationUnavailable 上游未提供受托授权契约，开售即"收款后无法充值"，
	// 因此即使队列、限流与心跳全绿也必须拒绝新收款（缺陷 02）。
	ErrSaleAuthorizationUnavailable = errors.New("recharge sale blocked: authorization contract unavailable")
	// ErrSaleBreakerOpen 熔断已被连续失败次数点亮：拒绝新收款，待受权人工恢复。
	ErrSaleBreakerOpen = errors.New("recharge breaker open")
	// ErrSaleBreakerUnavailable 熔断状态读取 / 解析失败：fail-closed 拒绝新收款，
	// 不得把损坏态当作未熔断放行。
	ErrSaleBreakerUnavailable = errors.New("recharge breaker unavailable")
	// ErrSaleSwitchOff 显式开售开关未开启（或未装配 / 缺行 / 坏数据 / 读取失败）：
	// 默认停售，只有受权开启开关后才允许走后续闸门。
	ErrSaleSwitchOff = errors.New("recharge sale switch off")
)

// 补偿扫描与查询退避参数。
const (
	reconcilePageSize = 100
	maxQueryBatch     = 100
	// queryInitialDelay 新受理任务首次查询间隔。
	queryInitialDelay = 3 * time.Second
	// queryLateWindow 受理超过该窗口后切换到长退避。
	queryLateWindow   = 30 * time.Second
	queryLateMinDelay = 5 * time.Second
	queryLateMaxDelay = 10 * time.Second
	// stallTimeout 累计无进展超过该时长转人工复核。
	stallTimeout = 30 * time.Minute
	// heartbeatMaxAge 心跳最大允许年龄；超过即判定 Worker 失活。
	heartbeatMaxAge = 3 * time.Minute
	// sessionSweepPageSize 过期会话回收每页条数。
	sessionSweepPageSize = 100
	// overdueAwaitingAuthAfter 已付款待补交任务的待跟进窗口：按父单不可变 paid_at 计算，
	// 满 3 小时仅生成待办与告警，不改任务状态、不冻结、不释放、不退款。
	overdueAwaitingAuthAfter = 3 * time.Hour
)

// ReconcileSubmitter 建单编排窄端口；实现为 SubmitService。
type ReconcileSubmitter interface {
	Submit(ctx context.Context, taskID uint, attempt uint64) error
	// ResolveUnknown 把领取后崩溃 / 租约过期的任务按未知请求处置，不恢复 queued。
	ResolveUnknown(ctx context.Context, taskID uint, attempt uint64, reason string) error
}

// ReconcilePoller 查询 / 落账编排窄端口；实现为 PollService。
type ReconcilePoller interface {
	Poll(ctx context.Context, taskID uint, attempt uint64) error
	ApplyResults(ctx context.Context, expected []gptcontract.QueryExpectation, results []gptcontract.Result) error
}

// OrphanReceiptRecovery 孤儿收款行回收窄端口；实现为支付充值服务。回收"支付已成功
// 但无 attributed 收款行"的记录，归属事务与回调一致。
type OrphanReceiptRecovery interface {
	RecoverOrphanReceipts(ctx context.Context) error
}

// ExpiredOrderCanceller 过期未付父单的取消窄端口；实现为订单服务 CancelExpiredOrder。
//
// 与下单后投递的延迟取消消息走同一入口：到期判定、到期时再核实收（已付则不放卡、
// 不重开）、释放预留卡与未付占位都在实现内完成。补偿扫描只负责"被发现"，不复制
// 任何关单规则（缺陷 37）。
type ExpiredOrderCanceller interface {
	CancelExpiredOrder(ctx context.Context, orderID uint) error
}

// ReconcileOptions 补偿扫描服务构造参数。
type ReconcileOptions struct {
	Store          gptcontract.Store
	Submitter      ReconcileSubmitter
	Poller         ReconcilePoller
	Merchant       gptcontract.Merchant
	Coordinator    gptcontract.RechargeCoordinator
	Versions       gptcontract.RechargeVersionResolver
	Alerts         gptcontract.AlertSink
	OrphanRecovery OrphanReceiptRecovery
	// ExpiredOrders 过期未付父单取消端口；nil 表示未装配，此时跳过该扫描步骤
	// （存量能力缺失不应让整轮扫描失败，但装配处必须显式传入）。
	ExpiredOrders ExpiredOrderCanceller
	// SaleDisabled 为总开关关闭标记：只拦"新收款"（下单 / 发起支付），
	// 回调验款、原单核查与售后不受影响。零值表示允许新收款。
	SaleDisabled bool
	// AuthCapability 上游受托授权契约能力；nil 或未就绪一律停售（fail-closed）。
	AuthCapability gptcontract.AuthCapability
	// Breaker 熔断判定闸门；nil 表示未装配（装配处必须显式传入）。
	Breaker gptcontract.BreakerGate
	// SaleSwitch 显式开售开关；nil 表示未装配，一律停售（允许销售需要显式授权，
	// 因此这里是 fail-closed，而不是"缺省即放行"）。
	SaleSwitch gptcontract.SaleSwitchGate
	// Reader 订单快照读取端口，用于按 SKU 解析真实 / Mock 通道。轮询对账的任务多带
	// 上游 UUID：Mock 前缀可在快照失败时直接定通道；未注入（测试 / 异常装配）且无前缀
	// 时归 unknown 出口，不阻断只读补偿查询。
	Reader gptcontract.OrderSnapshotReader
	Now    func() time.Time
}

// ReconcileService 周期补偿编排：过期租约回收、卡死转人工、到期任务入队与合并查询。
// 所有 Redis 操作（额度 / 心跳）均在数据库事务之外；收款落账不依赖 Redis。
type ReconcileService struct {
	store       gptcontract.Store
	submitter   ReconcileSubmitter
	poller      ReconcilePoller
	merchant    gptcontract.Merchant
	coordinator gptcontract.RechargeCoordinator
	versions    gptcontract.RechargeVersionResolver
	alerts      gptcontract.AlertSink
	orphan      OrphanReceiptRecovery
	expired     ExpiredOrderCanceller
	saleOff     bool
	authCap     gptcontract.AuthCapability
	breaker     gptcontract.BreakerGate
	saleSwitch  gptcontract.SaleSwitchGate
	reader      gptcontract.OrderSnapshotReader
	now         func() time.Time
	rng         *rand.Rand
}

// NewReconcileService 构造补偿扫描服务；缺省时钟取 UTC 当前时间。
func NewReconcileService(opts ReconcileOptions) *ReconcileService {
	requireNonNil(opts.Store, "store")
	requireNonNil(opts.Coordinator, "coordinator")
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	return &ReconcileService{
		store:       opts.Store,
		submitter:   opts.Submitter,
		poller:      opts.Poller,
		merchant:    opts.Merchant,
		coordinator: opts.Coordinator,
		versions:    opts.Versions,
		alerts:      opts.Alerts,
		orphan:      opts.OrphanRecovery,
		expired:     opts.ExpiredOrders,
		saleOff:     opts.SaleDisabled,
		authCap:     opts.AuthCapability,
		breaker:     opts.Breaker,
		saleSwitch:  opts.SaleSwitch,
		reader:      opts.Reader,
		now:         now,
		rng:         rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// Reconcile 执行一次补偿扫描：回收过期租约、卡死转人工、补发到期建单 / 查询任务，
// 合并同商户同窗口的在途查询。扫描走完才刷新共享心跳；单项失败不中断整轮。
func (s *ReconcileService) Reconcile(ctx context.Context, now time.Time) error {
	now = now.UTC()

	// 孤儿收款行回收：支付已成功但无 attributed 收款行的记录，按主键游标分页走同一
	// 归属事务；幂等可重入，单项失败不中断整轮。
	if s.orphan != nil {
		if err := s.orphan.RecoverOrphanReceipts(ctx); err != nil {
			s.alert("orphan_recovery_failed", nil, err)
		}
	}

	// 过期未付父单兜底：超时取消依赖下单后投递的延迟消息，提交后宕机或消息遗失会让
	// 父单永远停在待支付、卡与未付占位长期被占（缺陷 37）。这里按主键游标分页找出
	// "订单侧已到期仍待支付"的父单，交给与队列消息同一个 CancelExpiredOrder 入口：
	// 到期判定、到期时再核实收（已付不放卡）、释放预留卡与占位都在那里完成，补偿不复制
	// 关单规则。单项失败不中断整轮，留待下一轮重试（取消是幂等的）。
	if s.expired != nil {
		afterID := uint(0)
		for {
			page, err := s.store.ListExpiredPendingParents(now, afterID, reconcilePageSize)
			if err != nil {
				return err
			}
			for _, item := range page {
				afterID = item.TaskID
				// 到期判定在应用层按 Go 时间做：存储层只做状态粗筛，避免各后端时间列
				// 表示不一致导致 SQL 比较失真而漏扫（缺陷 37）。
				if item.ExpiresAt.IsZero() || item.ExpiresAt.After(now) {
					continue
				}
				if err := s.expired.CancelExpiredOrder(ctx, item.ParentOrderID); err != nil {
					s.alert("expired_order_cancel_failed", nil, err)
					continue
				}
				// 关单成功后尽力而为擦除绑定会话：密文清理是尽力而为的善后，失败只告警，
				// 不回滚关单结果、也不中断本页扫描。会话按父单 ID 绑定，按任务父单 ID 定位。
				// 这是兜底钩子：正常情况下 order 侧 CancelExpiredOrder 已擦，此处二次擦除
				// 幂等 no-op（终态 miss 不告警、不重复记事件），保留以防 order 侧未走到。
				if task, err := s.store.GetTaskByID(item.TaskID); err != nil {
					s.alert("session_erase_failed", nil, err)
				} else if task != nil && task.ParentOrderID != nil {
					s.eraseBoundSession(*task.ParentOrderID, gptdomain.EraseReasonOrderCancelled)
				}
			}
			if len(page) < reconcilePageSize {
				break
			}
		}
	}

	// 过期租约：submitting 按未知请求冻结转人工，不恢复 queued、不重放建单、不退款、不回池；
	// 凭据本体由 ResolveUnknown 按 manual_review 擦除。只扫租约（next_action_at）过期的
	// submitting，不用只覆盖 processing/verification 的 ListStuckInFlight 判断建单租约。
	afterID := uint(0)
	for {
		page, err := s.store.ListExpiredSubmitting(now, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		for _, task := range page {
			if err := s.submitter.ResolveUnknown(ctx, task.ID, uint64(task.AttemptNo), "lease_expired"); err != nil {
				s.alert("lease_expired_resolve_failed", task, err)
			}
			afterID = task.ID
		}
		if len(page) < reconcilePageSize {
			break
		}
	}

	// 卡死在途超过 30 分钟转人工。
	afterID = 0
	for {
		page, err := s.store.ListStuckInFlight(now, stallTimeout, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		for _, task := range page {
			s.markStuck(task, now)
			afterID = task.ID
		}
		if len(page) < reconcilePageSize {
			break
		}
	}

	// 已付未推进：已归属收款行但任务仍在 queued/submitting 且到期，仅把下次动作置为 now，
	// 交既有 submit/query 通道推进；不重放建单、不改状态。
	afterID = 0
	for {
		page, err := s.store.ListAttributedDueTasks(now, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		for _, task := range page {
			_, _ = s.store.ScheduleNextAction(task.ID, task.Version, now, now)
			afterID = task.ID
		}
		if len(page) < reconcilePageSize {
			break
		}
	}

	// 过期授权回收：queued 且未外发的任务授权过期后既不会再进排队（ListDueQueued 过滤
	// 过期授权），也不会进在途查询，必须原子撤销授权并退回 awaiting_auth，否则永久卡住
	// 且占着预留卡（缺陷 22）。CAS 未命中说明已并发领取 / 状态变化，交给那一轮。
	afterID = 0
	for {
		page, err := s.store.ListExpiredQueued(now, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		for _, task := range page {
			if _, err := s.store.ReleaseExpiredQueued(task.ID, task.Version, now); err != nil {
				s.alert("release_expired_queued_failed", task, err)
			}
			afterID = task.ID
		}
		if len(page) < reconcilePageSize {
			break
		}
	}

	// 到期排队任务补发建单任务；领取前取额由 Submit 闸门负责，耗尽保持 queued。
	afterID = 0
	for {
		page, err := s.store.ListDueQueued(now, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		for _, task := range page {
			if err := s.coordinator.EnqueueSubmit(task.ID, task.AttemptNo, 0); err != nil {
				s.alert("enqueue_submit_failed", task, err)
			}
			afterID = task.ID
		}
		if len(page) < reconcilePageSize {
			break
		}
	}

	// 到期在途任务合并查询。
	afterID = 0
	for {
		page, err := s.store.ListDueInProgress(now, afterID, reconcilePageSize)
		if err != nil {
			return err
		}
		s.reconcileQueries(ctx, page, now)
		if len(page) < reconcilePageSize {
			break
		}
		afterID = page[len(page)-1].ID
	}

	// 过期会话回收：TTL 到期只清零密文并置 expired，不推进履约任务、不退款、不放卡。
	if err := s.sweepExpiredSessions(ctx, now); err != nil {
		return err
	}

	// 已付款待补交满 3 小时：只生成待办 / 告警，不改状态、不冻结、不释放、不退款。
	s.reportOverdueAwaitingAuth(ctx, now)

	// 心跳口径：整轮扫描失败（任一类列表查询返回错误）已在前面直接 return，不写心跳；
	// 单项任务失败仅告警、不中断整轮，整轮走完后仍刷新心跳。写心跳失败不回滚已完成的补偿。
	if err := s.coordinator.MarkAlive(ctx); err != nil {
		s.alert("heartbeat_write_failed", nil, err)
	}
	return nil
}

// eraseBoundSession 按绑定订单 ID 尽力而为擦除会话密文（超时/取消/退款等业务结局的
// 善后钩子）。擦除只清密文与置 erased，不推进履约任务；失败只记 session_erase_failed
// 告警，绝不回滚或阻断调用方的业务动作。已终态（erased/expired 终态）幂等跳过。
// 日志事件只带 session_id/order_id/reason，不带 ref、token 或邮箱。
func (s *ReconcileService) eraseBoundSession(orderID uint, reason string) {
	if orderID == 0 {
		return
	}
	session, err := s.store.GetSessionByOrderID(orderID)
	if err != nil {
		s.alert("session_erase_failed", nil, err)
		return
	}
	if session == nil {
		return
	}
	ok, err := s.store.EraseSessionByOrderID(orderID, reason, s.now())
	if err != nil {
		s.alert("session_erase_failed", nil, err)
		return
	}
	if !ok {
		// CAS 未命中：并发已擦除 / 状态终态，交给那一轮，不算失败。
		return
	}
	logger.Infow("gpt_recharge_session_erased",
		"session_id", session.ID,
		"order_id", orderID,
		"reason", reason)
}

// sweepExpiredSessions 回收 TTL 到期的会话：只清零密文并置 expired，不推进履约任务
// 状态、不退款、不放卡。单条失败只累计告警、扫描继续；游标按主键升序分页，不重不漏。
func (s *ReconcileService) sweepExpiredSessions(ctx context.Context, now time.Time) error {
	afterID := uint(0)
	for {
		page, err := s.store.ListExpiredSessions(now, afterID, sessionSweepPageSize)
		if err != nil {
			return err
		}
		for _, session := range page {
			afterID = session.ID
			ok, err := s.store.ExpireSession(session.ID, now)
			if err != nil {
				s.alert("session_erase_failed", nil, err)
				continue
			}
			if !ok {
				// CAS 未命中：并发已擦除 / 状态变化，交给那一轮，不算失败。
				continue
			}
			logger.Infow("gpt_recharge_session_expired",
				"session_id", session.ID,
				"tenant_id", session.TenantID,
				"reason", gptdomain.EraseReasonExpired)
		}
		if len(page) < sessionSweepPageSize {
			break
		}
	}
	return nil
}

// reportOverdueAwaitingAuth 扫描已付款满 3 小时仍 awaiting_auth 的任务，逐条写待办日志与
// 告警。窗口只按父单不可变 paid_at 计算；本方法不做任何状态迁移、冻结、密文擦除或退款，
// 后续跟进由客服按证据裁决。单条失败不中断整轮扫描；游标按任务主键升序分页，不重不漏。
func (s *ReconcileService) reportOverdueAwaitingAuth(ctx context.Context, now time.Time) {
	paidBefore := now.Add(-overdueAwaitingAuthAfter)
	afterID := uint(0)
	for {
		page, err := s.store.ListAwaitingAuthPaidBefore(paidBefore, afterID, reconcilePageSize)
		if err != nil {
			s.alert("awaiting_auth_overdue_scan_failed", nil, err)
			return
		}
		for _, item := range page {
			afterID = item.TaskID
			paidAt := item.PaidAt.UTC()
			overdueHours := now.Sub(paidAt).Hours()
			// 日志 / 告警只带受控字段：task_id / order_id / paid_at / overdue_hours，
			// 不带凭据、邮箱或上游自由文本。
			logger.Warnw("gpt_recharge_awaiting_auth_overdue",
				"task_id", item.TaskID,
				"order_id", item.ParentOrderID,
				"paid_at", paidAt,
				"overdue_hours", math.Round(overdueHours*10)/10,
			)
			if s.alerts != nil {
				detail := fmt.Sprintf("order_id=%d paid_at=%s overdue_hours=%.1f",
					item.ParentOrderID, paidAt.Format(time.RFC3339), overdueHours)
				s.alerts.AlertRecharge("awaiting_auth_overdue", item.TaskID, item.AttemptNo, detail)
			}
		}
		if len(page) < reconcilePageSize {
			break
		}
	}
}

// ReadyForSale 判断是否允许新收款：队列启用、共享限流可达、共享心跳新鲜可读。
// 判活只认共享 Redis 心跳（Worker 从未启动 / 心跳从未写入 / 心跳过期均被拒绝），
// 不使用进程内调度器启动位——API 与 Worker 分进程时该内存位不是跨进程事实。
// 任一不满足即拒绝新单与发起支付；回调、原单核查与售后保留不受影响。
func (s *ReconcileService) ReadyForSale(ctx context.Context) error {
	if s.coordinator == nil {
		return ErrSaleNotReady
	}
	if s.saleOff {
		// 总开关关闭：停止一切新收款，但回调验款 / 原单核查 / 售后不走本闸（缺陷 14）。
		return ErrSaleDisabled
	}
	// 判定顺序固定为：配置开关 → 授权/能力 → 熔断 → 运行条件。
	// 任一层不满足即停售，后层不放宽前层；顺序本身是运维口径的一部分：
	// 开关未开时不消耗下游 Redis / 数据库判定，也不让"心跳新鲜"掩盖未授权。
	//
	// 1) 显式开售开关：默认关闭。缺行 / 坏数据 / 读取失败同样停售（fail-closed），
	//    不得把"读不到"当成"已开启"。关闭在下一次判定立即生效（每次读库，不缓存）。
	if s.saleSwitch == nil {
		return ErrSaleSwitchOff
	}
	if enabled, err := s.saleSwitch.SaleEnabled(); err != nil || !enabled {
		return ErrSaleSwitchOff
	}
	// 2) 授权契约与提交开关：收款能力不等于履约能力。上游只有拒绝桩时开售会把
	// "收款后无法充值"的风险留给买家；计划性暂停（提交开关关闭）同样默认停止新售。
	if s.authCap == nil || !s.authCap.AuthorizationContractReady() {
		return ErrSaleAuthorizationUnavailable
	}
	// 3) 熔断：熔断开 / 状态不可用都拒绝新售。放在运行条件之前，避免 Worker 失活
	// 与熔断同时存在时把资金风险掩盖成"未就绪"。
	if s.breaker != nil {
		switch err := s.breaker.Open(ctx); {
		case errors.Is(err, ErrSaleBreakerOpen):
			return ErrSaleBreakerOpen
		case errors.Is(err, ErrSaleBreakerUnavailable):
			return ErrSaleBreakerUnavailable
		case err != nil:
			return ErrSaleNotReady
		}
	}
	// 4) 运行条件：提交开关、队列、共享限流、共享心跳。任一不满足即停售。
	if !s.coordinator.SubmissionAllowed() {
		return ErrSaleDisabled
	}
	if !s.coordinator.QueueEnabled() {
		return ErrSaleDisabled
	}
	limiterOK, err := s.coordinator.RateLimiterAvailable(ctx)
	if err != nil || !limiterOK {
		return ErrSaleNotReady
	}
	last, err := s.coordinator.LastAlive(ctx)
	if err != nil {
		return ErrSaleNotReady
	}
	if last.IsZero() {
		return ErrSaleNotReady
	}
	if s.now().UTC().Sub(last) > heartbeatMaxAge {
		return ErrSaleStale
	}
	return nil
}

// reconcileQueries 先按实际路由通道（Mock 前缀 / MOCK001 快照 / 其余真实）分区，
// 再按商户 + 接口版本 + 授权到期窗口分组；同组内 UUID 合并到同一批查询，每个
// 100 条以内的子批独立获取通道专属商户槽并发起一次 Query / ApplyResults。
// 版本缺失 / 未知的商户 fail-closed：跳过该批外呼，重排下次动作并告警。
//
// 快照读取不做跨任务批量预取或缓存：本页最多 reconcilePageSize=100 个任务，逐任务
// 读取是可接受的额外读放大；Mock UUID 前缀可在快照失败时直接定通道，无需读快照。
func (s *ReconcileService) reconcileQueries(ctx context.Context, tasks []*gptdomain.Task, now time.Time) {
	type versionedGroup struct {
		channel gptcontract.Channel
		items   []*gptdomain.Task
	}
	groups := make(map[string]*versionedGroup)
	for _, task := range tasks {
		// 通道解析先于批次构造：即使同一 MerchantID / 版本 / 窗口，真实与 Mock 也
		// 必须拆成不同分组、不同槽位和不同上游调用。
		upstreamUUID := ""
		if task.UpstreamUUID != nil {
			upstreamUUID = *task.UpstreamUUID
		}
		channel, _, channelErr := resolveTaskChannel(s.reader, task.ParentOrderID, upstreamUUID)
		if channelErr != nil {
			// 前缀明确时不会到这里；其余快照失败按 unknown 继续（只读补偿不阻断），
			// 固定告警不含底层存储错误。
			s.alert(alertTaskChannelUnavailable, task, channelErr)
		}
		version, err := s.resolveVersion(task)
		if err != nil || !gptcontract.KnownRechargeVersion(version) {
			s.alert("merchant_version_unavailable", task, err)
			s.scheduleNext(task, now, 0)
			continue
		}
		key := s.groupKey(task, version, channel)
		group := groups[key]
		if group == nil {
			group = &versionedGroup{channel: channel}
			groups[key] = group
		}
		group.items = append(group.items, task)
	}
	for _, group := range groups {
		for start := 0; start < len(group.items); start += maxQueryBatch {
			end := start + maxQueryBatch
			if end > len(group.items) {
				end = len(group.items)
			}
			s.queryChunk(ctx, group.items[start:end], now, group.channel)
		}
	}
}

// resolveVersion 按商户解析接口版本；缺端口 / 错误 / 空版本返回错误，由调用方 fail-closed。
func (s *ReconcileService) resolveVersion(task *gptdomain.Task) (string, error) {
	if s.versions == nil {
		return "", errors.New("recharge version resolver missing")
	}
	var merchantID uint
	if task.MerchantID != nil {
		merchantID = *task.MerchantID
	}
	return s.versions.RechargeMerchantVersion(merchantID)
}

// queryChunk 处理同一通道 + 商户 + 版本 + 窗口分组内的一个查询子批。channel 由
// reconcileQueries 按任务实际路由解析并保证整批同质；槽位键按 real/mock/unknown 隔离。
func (s *ReconcileService) queryChunk(ctx context.Context, chunk []*gptdomain.Task, now time.Time, channel gptcontract.Channel) {
	if len(chunk) == 0 {
		return
	}
	slot, err := s.coordinator.TakeMerchantSlot(ctx, merchantEgress(channel, chunk[0].MerchantID))
	if err != nil || !slot {
		// 额度不足或限流不可用：保持在途，下一轮再来；不释放、不对外呼。
		for _, task := range chunk {
			s.scheduleNext(task, now, 0)
		}
		if err != nil {
			s.alert("query_slot_unavailable", chunk[0], err)
		}
		return
	}

	// 请求侧白名单：本批实际发出的 UUID 与其任务 / 版本 / 代次 / 商户一一对应，
	// 响应只能在这张名单内被认领（缺陷 21）。
	expected := make([]gptcontract.QueryExpectation, 0, len(chunk))
	ids := make([]string, 0, len(chunk))
	for _, task := range chunk {
		if task.UpstreamUUID == nil {
			continue
		}
		uuid := strings.TrimSpace(*task.UpstreamUUID)
		if uuid == "" {
			continue
		}
		merchantID := uint(0)
		if task.MerchantID != nil {
			merchantID = *task.MerchantID
		}
		ids = append(ids, uuid)
		expected = append(expected, gptcontract.QueryExpectation{
			UUID:       uuid,
			TaskID:     task.ID,
			Version:    task.Version,
			AttemptNo:  task.AttemptNo,
			MerchantID: merchantID,
		})
	}
	if len(ids) == 0 {
		return
	}
	results, err := s.merchant.Query(ctx, ids)
	retryAfter := retryAfterDelay(err)
	if err != nil {
		s.alert("reconcile_query_failed", chunk[0], err)
		for _, task := range chunk {
			s.scheduleNext(task, now, retryAfter)
		}
		return
	}
	_ = s.poller.ApplyResults(ctx, expected, results)
	for _, task := range chunk {
		s.scheduleNext(task, now, retryAfter)
	}
}

// markStuck 把超过 30 分钟无进展的在途任务转人工；状态机不允许的迁移由仓储 CAS 兜底。
func (s *ReconcileService) markStuck(task *gptdomain.Task, now time.Time) {
	reason := "stalled:" + string(task.Status)
	ok, err := s.store.MarkReviewAfterQuery(task.ID, task.Version, task.AttemptNo,
		reason, gptcontract.EvidenceLocalRecord, now)
	if err != nil || !ok {
		s.alert("stuck_review_failed", task, err)
		return
	}
	logManualReviewEntered(task.ID, task.AttemptNo, reason)
}

// scheduleNext 按退避策略推进下次动作时间；尊重上游 Retry-After。
func (s *ReconcileService) scheduleNext(task *gptdomain.Task, now time.Time, retryAfter time.Duration) {
	delay := s.queryDelay(task, now, retryAfter)
	_, _ = s.store.ScheduleNextAction(task.ID, task.Version, now.Add(delay), now)
}

func (s *ReconcileService) queryDelay(task *gptdomain.Task, now time.Time, retryAfter time.Duration) time.Duration {
	base := task.UpdatedAt
	if base.IsZero() {
		base = task.CreatedAt
	}
	age := now.Sub(base)
	var delay time.Duration
	if age < queryLateWindow {
		delay = queryInitialDelay
	} else {
		jitter := s.rng.Float64()
		delay = queryLateMinDelay + time.Duration(jitter*float64(queryLateMaxDelay-queryLateMinDelay))
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay < queryInitialDelay {
		delay = queryInitialDelay
	}
	return delay
}

// groupKey 按路由通道 + 商户 + 接口版本 + 授权到期窗口分组；同组内 UUID 合并到
// 同一批查询。通道是首段分区键：即使真实与 Mock 任务的 MerchantID、版本、到期窗口
// 完全相同，也会拆成独立分组、独立商户槽与独立上游查询（Task 10 隔离要求）。
func (s *ReconcileService) groupKey(task *gptdomain.Task, version string, channel gptcontract.Channel) string {
	merchant := "default"
	if task.MerchantID != nil {
		merchant = fmt.Sprintf("%d", *task.MerchantID)
	}
	expiry := "none"
	if task.GrantExpiresAt != nil {
		expiry = task.GrantExpiresAt.Truncate(10 * time.Minute).Format(time.RFC3339)
	}
	return string(channel) + "|" + merchant + "|" + version + "|" + expiry
}

func (s *ReconcileService) alert(kind string, task *gptdomain.Task, detail error) {
	if s.alerts == nil {
		return
	}
	attempt := 0
	id := uint(0)
	if task != nil {
		attempt = task.AttemptNo
		id = task.ID
	}
	// 与 submit/poll 同口径：上游商户错误只写安全描述（类别 + 白名单标签 + 数值码 +
	// 关联号），绝不把上游 message 原文带进告警（缺陷 28）。
	detailText := ""
	if detail != nil {
		detailText = truncate(gptcontract.SafeErrorDetail(detail), 200)
	}
	s.alerts.AlertRecharge(kind, id, attempt, detailText)
}

// retryAfterDelay 从错误链中提取上游 Retry-After；没有则返回 0。
func retryAfterDelay(err error) time.Duration {
	var ra *gptcontract.RetryAfterError
	if errors.As(err, &ra) {
		return ra.RetryAfter()
	}
	return 0
}

// ===== 显式开售开关（段二）=====
// 开售开关状态持久在 settings 的一条原子行内；键不进通用设置注册表，不能被通用后台
// 设置 API 直写放行，只能经受权开售端点改写。行内只记开关、操作者、原因与时间，
// 不含任何凭据、邮箱、卡密或上游自由文本。
const (
	saleSwitchSettingsKey = constants.SettingKeyGptRechargeSaleSwitch

	// eventSaleSwitchChanged 开售开关变更的结构化日志事件名。
	eventSaleSwitchChanged     = "gpt_recharge_sale_switch_changed"
	alertSaleSwitchUnavailable = "sale_switch_unavailable"
)

// SaleSwitch 显式开售开关：默认关闭，缺行 / 坏数据 / 读取失败一律按关闭处理
// （fail-closed），不得把"读不到"当成"已开启"。关闭立即生效：每次开售判定都读库，
// 不做进程内缓存，避免多实例 / 重启后的状态漂移。
type SaleSwitch struct {
	store  gptcontract.BreakerSettingsStore
	alerts gptcontract.AlertSink
	now    func() time.Time
}

// NewSaleSwitch 构造开售开关；store 为空时一律按关闭处理（装配处必须显式传入）。
func NewSaleSwitch(store gptcontract.BreakerSettingsStore, alerts gptcontract.AlertSink, now func() time.Time) *SaleSwitch {
	if now == nil {
		now = utcNow
	}
	return &SaleSwitch{store: store, alerts: alerts, now: now}
}

// SaleEnabled 判定开关是否开启。开关关闭、行缺失、行损坏、读取失败都返回 false；
// 只有明确读到 enabled=true 才允许继续走后续闸门。
func (s *SaleSwitch) SaleEnabled() (bool, error) {
	view, err := s.State()
	if err != nil {
		return false, err
	}
	return view.Enabled, nil
}

// State 读取开关只读快照。缺行按"关闭"返回，不报错（等价于默认关闭）；
// 读取失败与坏数据返回错误并告警，调用方据此停售。
func (s *SaleSwitch) State() (gptcontract.SaleSwitchView, error) {
	if s.store == nil {
		return gptcontract.SaleSwitchView{}, errors.New("sale switch store missing")
	}
	current, err := s.store.GetByKey(saleSwitchSettingsKey)
	if err != nil {
		s.alert(alertSaleSwitchUnavailable, "sale switch read failed")
		logger.Warnw("gpt_recharge_sale_switch_unavailable", "reason", "read_failed")
		return gptcontract.SaleSwitchView{}, err
	}
	view, err := saleSwitchFromJSON(current)
	if err != nil {
		s.alert(alertSaleSwitchUnavailable, "sale switch state malformed")
		logger.Warnw("gpt_recharge_sale_switch_unavailable", "reason", "malformed")
		return gptcontract.SaleSwitchView{}, err
	}
	return view, nil
}

// Set 受权改写开关：写操作者、原因与时间留痕，成功变更后落结构化日志。
// 写失败直接返回错误（操作者立即看到失败，不存在"以为开了其实没开"的静默态）。
func (s *SaleSwitch) Set(adminID uint, enabled bool, reason string) (gptcontract.SaleSwitchView, error) {
	if s.store == nil {
		return gptcontract.SaleSwitchView{}, errors.New("sale switch store missing")
	}
	reason = strings.TrimSpace(reason)
	if adminID == 0 || reason == "" {
		return gptcontract.SaleSwitchView{}, errors.New("sale switch write requires operator and reason")
	}
	operator := fmt.Sprintf("admin:%d", adminID)
	updatedAt := s.now().UTC().Format(time.RFC3339)
	view := gptcontract.SaleSwitchView{
		Enabled:   enabled,
		Operator:  operator,
		Reason:    reason,
		UpdatedAt: updatedAt,
	}
	if _, err := s.store.Mutate(saleSwitchSettingsKey, func(_ jsonmap.JSON, _ bool) (jsonmap.JSON, error) {
		return jsonmap.JSON{
			"enabled":    view.Enabled,
			"operator":   view.Operator,
			"reason":     view.Reason,
			"updated_at": view.UpdatedAt,
		}, nil
	}); err != nil {
		s.alert(alertSaleSwitchUnavailable, "sale switch write failed")
		logger.Warnw("gpt_recharge_sale_switch_write_failed", "enabled", enabled, "operator", operator)
		return gptcontract.SaleSwitchView{}, err
	}
	// 结构化留痕：事件名 + 开关 + 操作者 + 时间 + 原因。原因由经办人填写，
	// 属人工结论而非上游自由文本，长度由端点限制在 200 字内。
	logger.Infow(eventSaleSwitchChanged,
		"enabled", view.Enabled,
		"operator", view.Operator,
		"reason", view.Reason,
		"at", view.UpdatedAt,
	)
	return view, nil
}

// saleSwitchFromJSON 解析开关行。缺行 / 空行为关闭；enabled 缺失或类型错、非对象
// 都判为坏数据（由调用方停售），不得回退成默认开启或默认关闭的"猜"。
func saleSwitchFromJSON(value jsonmap.JSON) (gptcontract.SaleSwitchView, error) {
	if value == nil || len(value) == 0 {
		return gptcontract.SaleSwitchView{Enabled: false}, nil
	}
	raw, present := value["enabled"]
	if !present {
		return gptcontract.SaleSwitchView{}, errors.New("sale switch enabled field missing")
	}
	enabled, ok := raw.(bool)
	if !ok {
		return gptcontract.SaleSwitchView{}, errors.New("sale switch enabled field malformed")
	}
	view := gptcontract.SaleSwitchView{Enabled: enabled}
	if v, ok := value["operator"].(string); ok {
		view.Operator = v
	}
	if v, ok := value["reason"].(string); ok {
		view.Reason = v
	}
	if v, ok := value["updated_at"].(string); ok {
		view.UpdatedAt = v
	}
	return view, nil
}

// alert 只在配置了告警出口时上报告警；告警失败不影响 fail-closed 判定。
func (s *SaleSwitch) alert(kind, detail string) {
	if s.alerts == nil {
		return
	}
	// 开关不归属任何任务：task_id / attempt 用 0 表示全局告警。
	s.alerts.AlertRecharge(kind, 0, 0, detail)
}
