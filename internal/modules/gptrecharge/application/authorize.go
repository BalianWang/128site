package application

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"context"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/crypto"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

var (
	// ErrChallengeInvalid 挑战未知、已消费、过期、绑定订单 / 版本 / 代次 / 目标不符。
	ErrChallengeInvalid = errors.New("recharge challenge invalid")
	// ErrAuthorizationUnavailable 上游授权能力暂不可用（未配置之外的上游错误），保持停卖。
	ErrAuthorizationUnavailable = errors.New("recharge authorization unavailable")
)

// defaultChallengeTTL 是一次性挑战默认有效期；过期即拒，不可续用。
const defaultChallengeTTL = 10 * time.Minute

// AuthorizeOptions 是授权编排服务的构造参数。
type AuthorizeOptions struct {
	Store    gptcontract.Store
	Merchant gptcontract.Merchant
	Reader   gptcontract.OrderSnapshotReader
	// Queue 建单任务入队端口；缺省时确认后只靠周期补偿扫描补发。
	Queue gptcontract.RechargeTaskQueue
	// Alerts 告警出口；未注入时投递失败只留本地日志与补偿兜底。
	Alerts gptcontract.AlertSink
	// AESSecret 受限授权引用加密主密钥；IndexSecret 挑战 / 目标摘要 HMAC 密钥。
	AESSecret    string
	IndexSecret  string
	Secret       string
	ChallengeTTL time.Duration
	Now          func() time.Time
}

// AuthorizeService 编排一次性挑战签发、受限授权预览与确认排队。
// 事务内不访问上游；上游核验在事务外完成，确认时锁内重验挑战、访问权、目标、实收与版本。
type AuthorizeService struct {
	store        gptcontract.Store
	merchant     gptcontract.Merchant
	reader       gptcontract.OrderSnapshotReader
	queue        gptcontract.RechargeTaskQueue
	alerts       gptcontract.AlertSink
	now          func() time.Time
	challengeTTL time.Duration
	aesKey       []byte
	indexKey     []byte
}

// NewAuthorizeService 构造授权编排服务；AESSecret 派生授权引用加密主密钥，
// IndexSecret 派生挑战 / 目标摘要密钥；两者必须独立。
func NewAuthorizeService(opts AuthorizeOptions) *AuthorizeService {
	requireNonNil(opts.Store, "store")
	requireNonNil(opts.Merchant, "merchant")
	now := opts.Now
	if now == nil {
		now = utcNow
	}
	ttl := opts.ChallengeTTL
	if ttl <= 0 {
		ttl = defaultChallengeTTL
	}
	aesSecret := strings.TrimSpace(firstNonEmpty(opts.AESSecret, opts.Secret))
	indexSecret := strings.TrimSpace(firstNonEmpty(opts.IndexSecret, opts.Secret))
	sum := sha256.Sum256([]byte(indexSecret + "|contact-index"))
	return &AuthorizeService{
		store:        opts.Store,
		merchant:     opts.Merchant,
		reader:       opts.Reader,
		queue:        opts.Queue,
		alerts:       opts.Alerts,
		now:          now,
		challengeTTL: ttl,
		aesKey:       crypto.DeriveKey(aesSecret),
		indexKey:     sum[:],
	}
}

// StartAuthorization 为已付持单用户签发一次性挑战，绑定订单、访问版本、提交代次与到期时间。
func (s *AuthorizeService) StartAuthorization(_ context.Context, orderID uint, actor gptcontract.Actor) (gptcontract.Challenge, error) {
	task, err := s.ownedPaidTask(orderID, actor)
	if err != nil {
		return gptcontract.Challenge{}, err
	}

	buf := make([]byte, 16) // 128 位挑战随机量
	if _, err := rand.Read(buf); err != nil {
		return gptcontract.Challenge{}, err
	}
	challengeID := hex.EncodeToString(buf)
	now := s.now()
	digest := s.challengeDigest(task.ID, task.AccessVersion, task.AttemptNo, challengeID)
	expiresAt := now.Add(s.challengeTTL)

	if err := s.store.IssueChallenge(task.ID, task.Version, digest, expiresAt, now); err != nil {
		return gptcontract.Challenge{}, ErrAccessDenied
	}
	return gptcontract.Challenge{
		ID:            challengeID,
		OrderID:       orderID,
		AccessVersion: task.AccessVersion,
		AttemptNo:     task.AttemptNo,
		ExpiresAt:     expiresAt,
	}, nil
}

// PreviewGrant 事务外核验受限授权引用，只返回脱敏目标；目标不符拒绝，不绑定引用。
//
// 预览必须绑定到"发起它的那个挑战"（缺陷 20）：
//   - 调用方必须提交 challenge_id，其摘要须与任务当前在途挑战逐字一致且未过期；
//   - 上游授权必须回显同一个 challenge_id（契约未确认前缺字段即拒绝，fail-closed）；
//   - 绑定写入以该挑战摘要参与 CAS，重签后旧挑战的迟到预览命中 0 行被拒。
func (s *AuthorizeService) PreviewGrant(ctx context.Context, orderID uint, actor gptcontract.Actor, challengeID, ref string) (gptcontract.MaskedTarget, error) {
	task, err := s.ownedPaidTask(orderID, actor)
	if err != nil {
		return gptcontract.MaskedTarget{}, err
	}
	ref = strings.TrimSpace(ref)
	challengeID = strings.TrimSpace(challengeID)
	if ref == "" || challengeID == "" {
		return gptcontract.MaskedTarget{}, ErrChallengeInvalid
	}
	now := s.now()
	// 挑战必须先在本端在途且未过期：否则预览会写进一个不存在的/已废弃的上下文。
	if task.ChallengeDigest == nil || task.ChallengeExpiresAt == nil || !task.ChallengeExpiresAt.After(now) {
		return gptcontract.MaskedTarget{}, ErrChallengeInvalid
	}
	challengeDigest := s.challengeDigest(task.ID, task.AccessVersion, task.AttemptNo, challengeID)
	if challengeDigest != *task.ChallengeDigest {
		return gptcontract.MaskedTarget{}, ErrChallengeInvalid
	}

	grant, err := s.merchant.VerifyGrant(ctx, ref)
	if err != nil {
		// 未配置与上游错误分开映射：未配置透传契约错误，上游暂不可用归为不可用。
		if errors.Is(err, gptcontract.ErrMerchantGrantNotConfigured) || errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
			return gptcontract.MaskedTarget{}, err
		}
		return gptcontract.MaskedTarget{}, ErrAuthorizationUnavailable
	}

	// 充值目标只能来自已核验的授权：目标邮箱与账号 ID 都必须由上游授权给出且可比对。
	// 买家联系方式只用于找回与售后，绝不作为充值目标（缺陷 19）。
	accountID := strings.TrimSpace(grant.Target.AccountID)
	targetEmail := ContactNormalize(grant.Target.Email)
	if accountID == "" || !isRechargeTargetEmail(targetEmail) {
		return gptcontract.MaskedTarget{}, gptcontract.ErrGrantUncomparable
	}
	// 上游必须回显同一个挑战：不回显或回显别的挑战，都无法证明这份授权是针对本次
	// 挑战签发的，一律视为不可比对（供应商契约确认后可按契约收窄）。
	if grant.ChallengeID == "" || strings.TrimSpace(grant.ChallengeID) != challengeID {
		return gptcontract.MaskedTarget{}, gptcontract.ErrGrantUncomparable
	}
	// 目标摘要只由授权目标计算；上游不掌握本地 HMAC 索引密钥，返回值里的摘要
	// 不能直接当本地摘要用，这里归一成本地摘要后再复核引用与有效期。
	digest := s.targetDigest(targetEmail, accountID)
	grant.Target.Digest = digest
	if err := grant.Valid(now, digest); err != nil {
		return gptcontract.MaskedTarget{}, err
	}
	// 已绑定目标后不得替换账号或目标摘要；同邮箱不同账号、同账号换邮箱同样拒绝。
	if task.TargetAccountID != nil && *task.TargetAccountID != accountID {
		return gptcontract.MaskedTarget{}, gptcontract.ErrGrantTargetMismatch
	}
	if task.TargetDigest != nil && *task.TargetDigest != digest {
		return gptcontract.MaskedTarget{}, gptcontract.ErrGrantTargetMismatch
	}

	ciphertext, err := crypto.Encrypt(s.aesKey, ref)
	if err != nil {
		return gptcontract.MaskedTarget{}, ErrAccessDenied
	}
	// 目标邮箱只以密文留痕：提交时用它作为上游充值目标，联系方式不参与。
	targetEmailCiphertext, err := crypto.Encrypt(s.aesKey, targetEmail)
	if err != nil {
		return gptcontract.MaskedTarget{}, ErrAccessDenied
	}
	if err := s.store.BindGrantPreview(task.ID, task.Version, challengeDigest, ciphertext, digest, accountID, targetEmailCiphertext, grant.ExpiresAt, now); err != nil {
		return gptcontract.MaskedTarget{}, ErrAccessDenied
	}
	// 返回真正脱敏的预览：上游给的原文与摘要一律不外泄。
	return gptcontract.MaskedTarget{
		Email:     maskEmail(targetEmail),
		AccountID: maskedLabel(&accountID),
	}, nil
}

// isRechargeTargetEmail 判定授权目标是否是可用于充值的邮箱形态；形态不符即不可比对，
// 由调用方冻结待人工，不得退回用联系方式顶替。
func isRechargeTargetEmail(email string) bool {
	if email == "" || strings.ContainsAny(email, " \t\r\n") {
		return false
	}
	at := strings.Index(email, "@")
	if at <= 0 || at != strings.LastIndex(email, "@") {
		return false
	}
	local, domain := email[:at], email[at+1:]
	return local != "" && domain != "" && strings.Contains(domain, ".") &&
		!strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

// ConfirmGrant 锁内重验挑战、访问权、目标、实收与版本，同事务消费挑战并入队。
// 确认时不得替换引用或目标；过期、找回、换号或退款已撤销旧挑战。
func (s *AuthorizeService) ConfirmGrant(_ context.Context, orderID uint, actor gptcontract.Actor, challengeID string) error {
	task, err := s.loadOwned(orderID, actor)
	if err != nil {
		return err
	}
	// 已确认入队的单挑战已消费；重放挑战按无效挑战拒绝，而非访问权拒绝。
	if task.Status == gptdomain.StatusQueued {
		return ErrChallengeInvalid
	}
	if task.Status != gptdomain.StatusAwaitingAuth || task.FrozenReason != "" {
		return ErrAccessDenied
	}
	if err := s.requireAttributed(orderID); err != nil {
		return err
	}
	challengeID = strings.TrimSpace(challengeID)
	if challengeID == "" {
		return ErrChallengeInvalid
	}
	now := s.now()
	if task.GrantRefCiphertext == "" || task.GrantExpiresAt == nil || !task.GrantExpiresAt.After(now) || task.TargetAccountID == nil {
		return ErrChallengeInvalid
	}

	// 目标摘要必须由已核验的授权目标邮箱重算：联系方式与充值目标无关，
	// 用联系方式算摘要会让"手机号 / 异邮箱"买家无法确认（缺陷 19）。
	targetEmail, err := s.decryptTargetEmail(task)
	if err != nil {
		return ErrChallengeInvalid
	}
	digest := s.challengeDigest(task.ID, task.AccessVersion, task.AttemptNo, challengeID)
	targetDigest := s.targetDigest(targetEmail, *task.TargetAccountID)
	// 消费挑战与状态领取在同一事务内完成；领取失败整体回滚，挑战保留可重试。
	ok, err := s.store.ConsumeChallengeAndQueue(task.ID, task.Version, digest, targetDigest, now)
	if err != nil || !ok {
		return ErrChallengeInvalid
	}
	// 确认即投建单：排队到补偿扫描之间最多有一分钟空档，短授权窗口下等不起（缺陷 38）。
	// 投递失败只告警——任务已经是 queued，下一轮扫描按 due 条件仍会补发。
	if s.queue != nil {
		if err := s.queue.EnqueueSubmit(task.ID, task.AttemptNo, 0); err != nil {
			s.alert("enqueue_submit_failed", task, "submit task enqueue failed")
		}
	}
	return nil
}

// alert 记录调度类告警（如确认后投递失败）；未注入告警出口时静默，
// 业务结果不受影响——任务已是 queued，补偿扫描仍会补发。
func (s *AuthorizeService) alert(kind string, task *gptdomain.Task, detail string) {
	if s.alerts == nil || task == nil {
		return
	}
	s.alerts.AlertRecharge(kind, task.ID, task.AttemptNo, truncate(detail, 200))
}

// ownedPaidTask 复核访问权、任务状态、冻结与已归属实收；任一不满足返回 ErrAccessDenied。
func (s *AuthorizeService) ownedPaidTask(orderID uint, actor gptcontract.Actor) (*gptdomain.Task, error) {
	task, err := s.loadOwned(orderID, actor)
	if err != nil {
		return nil, err
	}
	if task.Status != gptdomain.StatusAwaitingAuth || task.FrozenReason != "" {
		return nil, ErrAccessDenied
	}
	if err := s.requireAttributed(orderID); err != nil {
		return nil, err
	}
	return task, nil
}

func (s *AuthorizeService) loadOwned(orderID uint, actor gptcontract.Actor) (*gptdomain.Task, error) {
	if orderID == 0 || actor.BrowserDigest == "" || actor.TenantID == "" {
		return nil, ErrAccessDenied
	}
	task, err := s.store.GetTaskByParentOrderID(orderID)
	if err != nil || task == nil {
		return nil, ErrAccessDenied
	}
	// 身份只认站点 + 浏览器摘要；版本以单笔任务为准，不参与鉴权（缺陷 35）。
	if task.TenantID != actor.TenantID || task.BrowserDigest != actor.BrowserDigest {
		return nil, ErrAccessDenied
	}
	return task, nil
}

func (s *AuthorizeService) requireAttributed(orderID uint) error {
	receipt, err := s.store.GetAttributedReceipt(orderID)
	if err != nil || receipt == nil {
		return ErrAccessDenied
	}
	if s.reader != nil {
		snapshot, err := s.reader.GetRechargeOrderSnapshot(orderID)
		if err != nil || snapshot.BizType != constants.FulfillmentTypeGPTRecharge {
			return ErrAccessDenied
		}
	}
	return nil
}

func (s *AuthorizeService) decryptTargetEmail(task *gptdomain.Task) (string, error) {
	if task == nil || task.TargetEmailCiphertext == "" {
		return "", ErrAccessDenied
	}
	email, err := crypto.Decrypt(s.aesKey, task.TargetEmailCiphertext)
	if err != nil {
		return "", err
	}
	return ContactNormalize(email), nil
}

func (s *AuthorizeService) decryptContact(task *gptdomain.Task) (string, error) {
	if task.ContactCiphertext == "" {
		return "", ErrAccessDenied
	}
	contact, err := crypto.Decrypt(s.aesKey, task.ContactCiphertext)
	if err != nil {
		return "", err
	}
	return ContactNormalize(contact), nil
}

func (s *AuthorizeService) challengeDigest(taskID uint, accessVersion uint64, attemptNo int, challengeID string) string {
	mac := hmac.New(sha256.New, s.indexKey)
	fmt.Fprintf(mac, "%d|%d|%d|%s", taskID, accessVersion, attemptNo, challengeID)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *AuthorizeService) targetDigest(email, accountID string) string {
	mac := hmac.New(sha256.New, s.indexKey)
	mac.Write([]byte(ContactNormalize(email)))
	mac.Write([]byte("|"))
	mac.Write([]byte(strings.TrimSpace(accountID)))
	return hex.EncodeToString(mac.Sum(nil))
}
