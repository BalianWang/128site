package queueadapter

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/queue"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

// 编译期保证协调器实现充值协调端口。
var _ gptcontract.RechargeCoordinator = (*Coordinator)(nil)

// 默认共享外呼预算与窗口：110 次 / 60 秒（低于 120 上限，保留余量），含失败与补查。
const (
	defaultRateBudget = 110
	defaultRateWindow = 60 * time.Second
	heartbeatTTL      = 180 * time.Second
)

// errCoordinatorUnavailable Redis 不可用；额度取失败保持排队，收款不依赖 Redis。
var errCoordinatorUnavailable = errors.New("recharge coordinator redis unavailable")

// Client 队列客户端窄端口，由 internal/queue.Client 实现。
type Client interface {
	EnqueueGptRechargeSubmit(payload queue.RechargeTaskPayload, opts ...asynq.Option) error
	EnqueueGptRechargeQuery(payload queue.RechargeTaskPayload, delay time.Duration) error
	EnqueueGptRechargeReconcile() error
}

// CoordinatorConfig 共享协调器构造参数。
type CoordinatorConfig struct {
	Client            Client
	Redis             redis.Cmdable
	QueueEnabled      bool
	SubmissionAllowed bool
	Env               string
	QueueName         string
	Budget            int
	Window            time.Duration
}

// Coordinator 实现充值任务入队、共享外呼限流、共享心跳与队列状态判断。
// 所有 Redis 操作均在数据库事务之外；Redis 缺失时按不可用 fail-closed。
type Coordinator struct {
	client            Client
	redis             redis.Cmdable
	queueEnabled      bool
	submissionAllowed bool
	env               string
	queueName         string
	budget            int
	window            time.Duration
	now               func() time.Time
}

// NewCoordinator 构造协调器；缺省预算 110 / 60 秒，环境与队列名缺省 default。
func NewCoordinator(cfg CoordinatorConfig) *Coordinator {
	budget := cfg.Budget
	if budget <= 0 {
		budget = defaultRateBudget
	}
	window := cfg.Window
	if window <= 0 {
		window = defaultRateWindow
	}
	env := strings.TrimSpace(cfg.Env)
	if env == "" {
		env = "default"
	}
	queueName := strings.TrimSpace(cfg.QueueName)
	if queueName == "" {
		queueName = queue.DefaultQueue
	}
	return &Coordinator{
		client:            cfg.Client,
		redis:             cfg.Redis,
		queueEnabled:      cfg.QueueEnabled,
		submissionAllowed: cfg.SubmissionAllowed,
		env:               env,
		queueName:         queueName,
		budget:            budget,
		window:            window,
		now:               utcNow,
	}
}

// slotScript 滚动窗口计数：清理窗口外成员后计数，未超限才写入。
// 每次取额（建单 / 查询 / 补查 / 失败重试）都计一次，超限返回 0。
var slotScript = redis.NewScript(`
local key = KEYS[1]
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]
redis.call("ZREMRANGEBYSCORE", key, 0, now - window)
local count = redis.call("ZCARD", key)
if count >= limit then
  return 0
end
redis.call("ZADD", key, now, member)
redis.call("EXPIRE", key, math.ceil(window / 1000))
return 1
`)

// ---- 任务入队 ----

// EnqueueSubmit 入队建单任务；队列禁用时返回 nil，但不得被当作可用。
func (c *Coordinator) EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error {
	if c.client == nil {
		return nil
	}
	return c.client.EnqueueGptRechargeSubmit(queue.RechargeTaskPayload{TaskID: taskID, Attempt: uint64(attempt)}, asynq.ProcessIn(delay))
}

// EnqueueQuery 入队单笔查询任务。
func (c *Coordinator) EnqueueQuery(taskID uint, attempt int, delay time.Duration) error {
	if c.client == nil {
		return nil
	}
	return c.client.EnqueueGptRechargeQuery(queue.RechargeTaskPayload{TaskID: taskID, Attempt: uint64(attempt)}, delay)
}

// EnqueueReconcile 入队一次周期补偿扫描。
func (c *Coordinator) EnqueueReconcile() error {
	if c.client == nil {
		return nil
	}
	return c.client.EnqueueGptRechargeReconcile()
}

// ---- 共享外呼额度（SubmitGate） ----

// SubmissionAllowed 新提交开关是否开启。
func (c *Coordinator) SubmissionAllowed() bool {
	return c.submissionAllowed
}

// TakeMerchantSlot 按出口取一个滚动窗口额度；(false, nil) 表示额度不足，任务保持排队。
// Redis 不可用返回错误，调用方保持排队、暂停外呼。
func (c *Coordinator) TakeMerchantSlot(ctx context.Context, egress string) (bool, error) {
	if c.redis == nil {
		return false, errCoordinatorUnavailable
	}
	now := c.now()
	nowMs := now.UnixMilli()
	member := strconv.FormatInt(nowMs, 10) + ":" + strconv.FormatInt(rand.Int63(), 10)
	result, err := slotScript.Run(ctx, c.redis, []string{c.rateKey(egress)},
		nowMs, c.window.Milliseconds(), c.budget, member).Result()
	if err != nil {
		return false, err
	}
	allowed, _ := result.(int64)
	return allowed == 1, nil
}

// ReleaseMerchantSlot 归还额度；计数型窗口无预留令牌，无需归还。
func (c *Coordinator) ReleaseMerchantSlot(_ context.Context) {}

// ---- 共享心跳 ----

// MarkAlive 在一次成功扫描完成后写入本环境 / 本队列心跳；扫描未成功不得调用。
func (c *Coordinator) MarkAlive(ctx context.Context) error {
	if c.redis == nil {
		return errCoordinatorUnavailable
	}
	return c.redis.Set(ctx, c.heartbeatKey(), c.now().Format(time.RFC3339Nano), heartbeatTTL).Err()
}

// LastAlive 读取最近一次成功扫描心跳；不存在返回零值与 nil，读取失败返回错误。
func (c *Coordinator) LastAlive(ctx context.Context) (time.Time, error) {
	if c.redis == nil {
		return time.Time{}, errCoordinatorUnavailable
	}
	value, err := c.redis.Get(ctx, c.heartbeatKey()).Result()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	last, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, nil
	}
	return last, nil
}

// ---- 队列 / 限流状态 ----

// QueueEnabled 队列配置是否启用。
func (c *Coordinator) QueueEnabled() bool { return c.queueEnabled }

// RateLimiterAvailable 共享限流（Redis）是否可达；Redis 缺失或 PING 失败返回 false。
// 限流不可用时新收款 fail-closed，不把额度探测失败当作可用。
func (c *Coordinator) RateLimiterAvailable(ctx context.Context) (bool, error) {
	if c.redis == nil {
		return false, errCoordinatorUnavailable
	}
	if err := c.redis.Ping(ctx).Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Coordinator) rateKey(egress string) string {
	egress = strings.TrimSpace(egress)
	if egress == "" {
		egress = "default"
	}
	return fmt.Sprintf("gpt:rate:%s:%s:%s", c.env, c.queueName, egress)
}

func (c *Coordinator) heartbeatKey() string {
	return fmt.Sprintf("gpt:heartbeat:%s:%s", c.env, c.queueName)
}

// utcNow 每次调用都重新取当前 UTC 时间。`time.Now().UTC` 是**方法值**，绑定在求值时
// 的那一刻：把它当默认时钟注入，会让长时间运行的进程一直用"构造瞬间"的时间。
func utcNow() time.Time { return time.Now().UTC() }
