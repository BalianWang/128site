// Package credential 会话凭据服务：提交落库（密文 + 带密钥摘要）、买家销毁、
// 补交绑定与提交边界读取 / 擦除。明文凭据只在本包及提交上游的调用栈内存在，
// 不进日志、错误串、URL 与持久化存储。
package credential

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/crypto"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// 结构化日志事件名（一次定义，后续检索口径不得改名）。只携带受控标识与截断摘要，
// 绝不落会话原文、完整邮箱或账号。
const (
	eventSessionCreated  = "gpt_recharge_session_created"
	eventSessionAttached = "gpt_recharge_session_attached"
	eventSessionConsumed = "gpt_recharge_session_consumed"
	eventSessionErased   = "gpt_recharge_session_erased"
)

// emailIndexPrefix 取邮箱带密钥索引的截断前缀（前 8 位）；索引本身是 HMAC 摘要，
// 前缀不可逆、不可反推邮箱原文。
func emailIndexPrefix(index string) string {
	index = strings.TrimSpace(index)
	if len(index) > 8 {
		return index[:8]
	}
	return index
}

// SessionStore 是凭据服务持久化窄端口：只收录本服务用到的会话能力，
// 不把整个领域仓储暴露为依赖面。摘要派生方法一并走端口，派生规则单一留在仓储侧。
type SessionStore interface {
	// CreateSession 在调用方事务内落库充值会话；密文是唯一凭据列。
	CreateSession(session *gptdomain.Session) error
	// GetSessionByRefDigest 按 ref 带密钥摘要查询会话；不存在返回 (nil, nil)。
	GetSessionByRefDigest(refDigest string) (*gptdomain.Session, error)
	// GetSessionByOrderID 按绑定订单 ID 查询会话；不存在返回 (nil, nil)。
	GetSessionByOrderID(orderID uint) (*gptdomain.Session, error)
	// ListSessionsByOrderIDs 按父订单 ID 批量回读会话行；后台列表对齐脱敏事实用。
	ListSessionsByOrderIDs(orderIDs []uint) ([]*gptdomain.Session, error)
	// BindSessionToOrder 条件绑定：仅 attached 且未绑单可绑定；命中一行返回 true。
	BindSessionToOrder(sessionID, orderID uint, now time.Time) (bool, error)
	// EraseSession 清空密文并置 erased；条件不命中返回 (false, ErrSessionNotAttachable)。
	EraseSession(sessionID uint, reason string, now time.Time) (bool, error)
	// GetTaskByParentOrderID 按父订单 ID 读取任务归属；不存在返回 (nil, nil)。
	GetTaskByParentOrderID(parentOrderID uint) (*gptdomain.Task, error)
	// Claim 按版本 + 原状态 CAS 推进任务状态；条件不命中返回 (false, nil)。
	Claim(id uint, version uint64, from, to gptdomain.Status, now time.Time) (bool, error)
	// ResumeExpiredReview 会话过期类人工复核单受控恢复：manual_review → awaiting_auth，
	// 清冻结原因；条件不命中返回 (false, nil)。
	ResumeExpiredReview(id uint, version uint64, now time.Time) (bool, error)
	// SupersedeSessionForOrder 释放订单旧会话绑单（未擦除按 superseded 擦除），为新行让位。
	SupersedeSessionForOrder(orderID uint, now time.Time) (bool, error)
	// SessionRefDigest 计算 ref 带密钥摘要；明文 ref 不落库、不可反查。
	SessionRefDigest(ref string) (string, error)
	// SessionEmailIndex 计算邮箱带密钥检索索引（小写去空格归一化）。
	SessionEmailIndex(email string) (string, error)
}

// Options 是凭据服务的构造参数。
type Options struct {
	Store SessionStore
	// Queue 补交推进成功后的入队端口；仅 CAS 命中后投递一次。
	Queue gptcontract.RechargeTaskQueue
	// AESSecret 派生 AES-256-GCM 密钥；索引密钥由仓储侧持有，服务不经手。
	AESSecret string
	Now       func() time.Time
}

// Result 是提交会话回执：只含可对外暴露的掩码与引用，不含任何凭据原文。
type Result struct {
	SessionRef      string
	ExpiresAt       time.Time
	EmailMasked     string
	AccountIDMasked string
}

// Service 编排买家会话的提交、销毁、补交绑定与提交边界凭据读取 / 擦除。
type Service struct {
	store  SessionStore
	queue  gptcontract.RechargeTaskQueue
	aesKey []byte
	now    func() time.Time
}

// NewService 构造凭据服务；store 缺失时 fail-closed panic，不静默放行。
func NewService(opts Options) *Service {
	if opts.Store == nil {
		panic("gpt recharge credential service: store is nil")
	}
	now := opts.Now
	if now == nil {
		// 必须是函数字面量：写 `time.Now().UTC` 会绑定调用那一刻的 Time 值，
		// 得到一个恒返回启动瞬间的时钟，使会话 TTL 在启动 30 分钟后全部立即过期。
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		store:  opts.Store,
		queue:  opts.Queue,
		aesKey: crypto.DeriveKey(strings.TrimSpace(opts.AESSecret)),
		now:    now,
	}
}

// 编译期确保服务满足履约提交边界凭据端口（T11 消费）。
var _ gptcontract.SessionCredentialSource = (*Service)(nil)

// sessionPayload 是密文列内部的 JSON 形态；键名与上游会话字段一一对应，
// 解密只发生在提交上游的调用栈内。
type sessionPayload struct {
	Email        string `json:"email"`
	AccountID    string `json:"account_id"`
	AccessToken  string `json:"access_token"`
	SessionToken string `json:"session_token"`
}

// Submit 解析并本地预校验买家会话，通过后加密落库；校验失败在落库前拒绝。
// 回执只回掩码与随机引用，凭据原文不进响应、日志与错误串。
func (s *Service) Submit(ctx context.Context, tenantID, browserDigest, raw string) (Result, error) {
	result := Result{}
	tenantID = strings.TrimSpace(tenantID)
	browserDigest = strings.TrimSpace(browserDigest)
	if tenantID == "" || browserDigest == "" {
		return result, gptcontract.ErrSessionNotFound
	}

	cred, err := ParseSessionJSON(raw)
	if err != nil {
		return result, err
	}
	now := s.now()
	if err := ValidateCredential(cred, now); err != nil {
		return result, err
	}

	ref, err := newSessionRef()
	if err != nil {
		return result, err
	}
	refDigest, err := s.store.SessionRefDigest(ref)
	if err != nil {
		return result, err
	}
	emailIndex, err := s.store.SessionEmailIndex(cred.Email)
	if err != nil {
		return result, err
	}
	payload, err := json.Marshal(sessionPayload{
		Email:        cred.Email,
		AccountID:    cred.AccountID,
		AccessToken:  cred.AccessToken,
		SessionToken: cred.SessionToken,
	})
	if err != nil {
		return result, err
	}
	ciphertext, err := crypto.Encrypt(s.aesKey, string(payload))
	if err != nil {
		return result, err
	}

	session := &gptdomain.Session{
		TenantID:          tenantID,
		RefDigest:         refDigest,
		BrowserDigest:     browserDigest,
		PayloadCiphertext: ciphertext,
		EmailIndex:        emailIndex,
		EmailMasked:       MaskEmail(cred.Email),
		AccountMasked:     MaskAccountID(cred.AccountID),
		State:             gptdomain.SessionAttached,
		ExpiresAt:         now.Add(gptdomain.SessionTTL),
	}
	if err := s.store.CreateSession(session); err != nil {
		return result, err
	}
	logger.Infow(eventSessionCreated,
		"session_id", session.ID,
		"tenant_id", session.TenantID,
		"email_index_prefix", emailIndexPrefix(session.EmailIndex))

	result.SessionRef = ref
	result.ExpiresAt = session.ExpiresAt
	result.EmailMasked = MaskEmail(cred.Email)
	result.AccountIDMasked = MaskAccountID(cred.AccountID)
	return result, nil
}

// Destroy 按 ref 摘要 + 浏览器摘要双条件定位会话，随后擦除凭据本体。
// 跨浏览器 / 不存在统一返回 ErrSessionNotFound，不探测会话是否存在。
func (s *Service) Destroy(ctx context.Context, tenantID, ref, browserDigest string) error {
	tenantID = strings.TrimSpace(tenantID)
	browserDigest = strings.TrimSpace(browserDigest)
	ref = strings.TrimSpace(ref)
	if tenantID == "" || browserDigest == "" || ref == "" {
		return gptcontract.ErrSessionNotFound
	}
	refDigest, err := s.store.SessionRefDigest(ref)
	if err != nil {
		return err
	}
	session, err := s.store.GetSessionByRefDigest(refDigest)
	if err != nil {
		return err
	}
	if session == nil || session.TenantID != tenantID || session.BrowserDigest != browserDigest {
		return gptcontract.ErrSessionNotFound
	}
	ok, err := s.store.EraseSession(session.ID, gptdomain.EraseReasonBuyerDestroyed, s.now())
	if err != nil {
		return err
	}
	if !ok {
		return gptcontract.ErrSessionNotAttachable
	}
	logger.Infow(eventSessionErased,
		"session_id", session.ID,
		"order_id", orderIDOrZero(session.OrderID),
		"reason", gptdomain.EraseReasonBuyerDestroyed)
	return nil
}

// AttachToOrder 把已提交、未绑单的会话绑定到目标订单，并按合法边把任务推进到 queued：
//   - awaiting_auth（未冻结）：awaiting_auth → queued；
//   - manual_review 且冻结原因为会话过期类：manual_review → awaiting_auth → queued，清冻结原因。
//
// 其余目标（queued / submitting / processing / verification / 终态，以及 manual_review 下
// 结局不明、卡不可用、业务拒绝、协议错误、冲突、错卡、歧义、upstream_failed:* 等任何非会话
// 过期冻结）一律拒绝。CAS 未命中不入队；入队只在 CAS 成功后投递一次。
func (s *Service) AttachToOrder(ctx context.Context, tenantID string, orderID uint, ref, browserDigest string) error {
	tenantID = strings.TrimSpace(tenantID)
	browserDigest = strings.TrimSpace(browserDigest)
	ref = strings.TrimSpace(ref)
	if tenantID == "" || browserDigest == "" || ref == "" || orderID == 0 {
		return gptcontract.ErrSessionNotFound
	}
	refDigest, err := s.store.SessionRefDigest(ref)
	if err != nil {
		return err
	}
	session, err := s.store.GetSessionByRefDigest(refDigest)
	if err != nil {
		return err
	}
	if session == nil || session.TenantID != tenantID || session.BrowserDigest != browserDigest {
		return gptcontract.ErrSessionNotFound
	}
	// 目标订单归属双校验：会话与订单必须同属当前 actor，跨买家订单不可绑定；
	// 订单不存在与不属于当前买家统一归 ErrSessionNotFound，不探测存在性。
	task, err := s.store.GetTaskByParentOrderID(orderID)
	if err != nil {
		return err
	}
	if task == nil || task.TenantID != tenantID || task.BrowserDigest != browserDigest {
		return gptcontract.ErrSessionNotFound
	}
	now := s.now()
	if session.State != gptdomain.SessionAttached || session.OrderID != nil {
		return gptcontract.ErrSessionOrderConflict
	}
	if !session.ExpiresAt.After(now) {
		return gptcontract.ErrSessionNotAttachable
	}

	// 目标可补交判定：只有未冻结的待授权单，或会话过期类冻结的人工复核单可以被重新推出。
	// 待授权单一旦带冻结原因即视为在途冻结，fail-closed 拒绝，不放行补交。
	recoverable := task.Status == gptdomain.StatusManualReview && gptdomain.IsSessionExpiredReason(task.FrozenReason)
	unfrozenAuth := task.Status == gptdomain.StatusAwaitingAuth && task.FrozenReason == ""
	if !unfrozenAuth && !recoverable {
		return gptcontract.ErrSessionNotAttachable
	}

	// 释放旧会话绑单（换号 / 恢复）：旧行未擦除按 superseded 擦除，已擦除行只让位。
	if _, err := s.store.SupersedeSessionForOrder(orderID, now); err != nil {
		return err
	}
	bound, err := s.store.BindSessionToOrder(session.ID, orderID, now)
	if err != nil {
		return err
	}
	if !bound {
		return gptcontract.ErrSessionOrderConflict
	}
	logger.Infow(eventSessionAttached,
		"session_id", session.ID,
		"order_id", orderID)

	// 任务状态推进：CAS 命中才入队；任一步未命中一律拒绝，不投递、不重复推进。
	// CAS 未命中时把本次刚绑定的新会话就地让位擦除（密文清零、释放绑单位），
	// 拒绝路径不留驻留密文与悬挂绑定；旧会话已被让位属预期，无需保留。
	rollbackNewBind := func() {
		_, _ = s.store.SupersedeSessionForOrder(orderID, now)
	}
	version := task.Version
	if recoverable {
		resumed, err := s.store.ResumeExpiredReview(task.ID, version, now)
		if err != nil {
			return err
		}
		if !resumed {
			rollbackNewBind()
			return gptcontract.ErrSessionNotAttachable
		}
		version++
	}
	queued, err := s.store.Claim(task.ID, version, gptdomain.StatusAwaitingAuth, gptdomain.StatusQueued, now)
	if err != nil {
		return err
	}
	if !queued {
		rollbackNewBind()
		return gptcontract.ErrSessionNotAttachable
	}
	if s.queue != nil {
		if err := s.queue.EnqueueSubmit(task.ID, task.AttemptNo, 0); err != nil {
			return err
		}
	}
	return nil
}

// LoadForSubmit 按绑定订单 ID 解出会话凭据；解密只在提交上游调用栈内发生。
// 未绑定 / 已擦除的会话返回 ErrSessionNotFound，明文不进日志与错误串。
func (s *Service) LoadForSubmit(ctx context.Context, orderID uint) (gptcontract.Credential, uint, error) {
	if orderID == 0 {
		return gptcontract.Credential{}, 0, gptcontract.ErrSessionNotFound
	}
	session, err := s.store.GetSessionByOrderID(orderID)
	if err != nil {
		return gptcontract.Credential{}, 0, err
	}
	if session == nil || session.PayloadCiphertext == "" || session.State == gptdomain.SessionErased {
		return gptcontract.Credential{}, 0, gptcontract.ErrSessionNotFound
	}
	plain, err := crypto.Decrypt(s.aesKey, session.PayloadCiphertext)
	if err != nil {
		return gptcontract.Credential{}, 0, gptcontract.ErrSessionNotFound
	}
	var payload sessionPayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return gptcontract.Credential{}, 0, gptcontract.ErrSessionNotFound
	}
	return gptcontract.Credential{
		Email:        payload.Email,
		AccountID:    payload.AccountID,
		AccessToken:  payload.AccessToken,
		SessionToken: payload.SessionToken,
	}, session.ID, nil
}

// PeekByRef 按 ref 摘要 + 租户 + 浏览器摘要只读解出会话凭据：不推进状态、不落库、
// 不写日志。供下单前的账号订阅核验使用；会话不存在 / 跨浏览器 / 非 attached /
// 已过期 / 密文损坏统一返回 ErrSessionNotFound（不探测存在性）。明文只在返回值与
// 本调用栈内存在，不进日志与错误串。
func (s *Service) PeekByRef(ctx context.Context, tenantID, browserDigest, ref string) (gptcontract.Credential, error) {
	tenantID = strings.TrimSpace(tenantID)
	browserDigest = strings.TrimSpace(browserDigest)
	ref = strings.TrimSpace(ref)
	if tenantID == "" || browserDigest == "" || ref == "" {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	refDigest, err := s.store.SessionRefDigest(ref)
	if err != nil {
		return gptcontract.Credential{}, err
	}
	session, err := s.store.GetSessionByRefDigest(refDigest)
	if err != nil {
		return gptcontract.Credential{}, err
	}
	if session == nil || session.TenantID != tenantID || session.BrowserDigest != browserDigest {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	if session.State != gptdomain.SessionAttached || !session.ExpiresAt.After(s.now()) {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	if session.PayloadCiphertext == "" {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	plain, err := crypto.Decrypt(s.aesKey, session.PayloadCiphertext)
	if err != nil {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	var payload sessionPayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	return gptcontract.Credential{
		Email:        payload.Email,
		AccountID:    payload.AccountID,
		AccessToken:  payload.AccessToken,
		SessionToken: payload.SessionToken,
	}, nil
}

// EraseAfterSubmit 在得到明确结局后擦除凭据本体；已擦除行幂等返回，不报错。
func (s *Service) EraseAfterSubmit(ctx context.Context, sessionID uint, reason string) error {
	reason = strings.TrimSpace(reason)
	if sessionID == 0 || reason == "" {
		return nil
	}
	_, err := s.store.EraseSession(sessionID, reason, s.now())
	if err != nil && !errors.Is(err, gptcontract.ErrSessionNotAttachable) {
		return err
	}
	// 幂等：已擦除行（条件不命中或状态终态）不报错。
	return nil
}

// ListSessionFacts 后台列表批量回读会话脱敏事实：只读状态 / 不可逆展示列 / 擦除时点，
// 不解密任何行——明文只在提交上游调用栈内存在。批量查询失败向上返回，不静默降级为空表。
func (s *Service) ListSessionFacts(ctx context.Context, orderIDs []uint) ([]gptcontract.SessionFact, error) {
	rows, err := s.store.ListSessionsByOrderIDs(orderIDs)
	if err != nil {
		return nil, err
	}
	facts := make([]gptcontract.SessionFact, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		fact := gptcontract.SessionFact{
			State:         string(row.State),
			EmailMasked:   row.EmailMasked,
			AccountMasked: row.AccountMasked,
			ErasedAt:      row.ErasedAt,
		}
		if row.OrderID != nil {
			fact.OrderID = *row.OrderID
		}
		facts = append(facts, fact)
	}
	return facts, nil
}

// RevealForAdmin 后台二次确认审计后只读单笔会话事实：仅邮箱为受控明文 PII，账号回掩码；
// 密文缺失 / 已擦除返回 Revealable=false，由传输层判 410。解密失败归 ErrSessionNotFound，
// 令牌原文不进返回值、不进日志。
func (s *Service) RevealForAdmin(ctx context.Context, orderID uint) (gptcontract.SessionReveal, error) {
	if orderID == 0 {
		return gptcontract.SessionReveal{}, gptcontract.ErrSessionNotFound
	}
	row, err := s.store.GetSessionByOrderID(orderID)
	if err != nil {
		return gptcontract.SessionReveal{}, err
	}
	reveal := gptcontract.SessionReveal{}
	if row != nil {
		reveal.State = string(row.State)
		reveal.ErasedAt = row.ErasedAt
	}
	if row == nil || row.PayloadCiphertext == "" || row.State == gptdomain.SessionErased || strings.TrimSpace(row.EraseReason) != "" {
		return reveal, nil
	}
	email, account, ok := s.decryptIdentity(row)
	if !ok {
		return reveal, nil
	}
	reveal.Email = email
	reveal.AccountID = MaskAccountID(account)
	reveal.Fingerprint = gptcontract.EvidenceFingerprint(email)
	reveal.Revealable = true
	return reveal, nil
}

// decryptIdentity 解出会话密文内的邮箱与账号 ID；令牌字段解出后不保留。
// 密文缺失 / 损坏返回 ok=false。
func (s *Service) decryptIdentity(row *gptdomain.Session) (email, account string, ok bool) {
	if row == nil || row.PayloadCiphertext == "" {
		return "", "", false
	}
	plain, err := crypto.Decrypt(s.aesKey, row.PayloadCiphertext)
	if err != nil {
		return "", "", false
	}
	var payload sessionPayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return "", "", false
	}
	return payload.Email, payload.AccountID, true
}

// RefDigest 对外暴露 ref 带密钥摘要，供下单事务内按摘要定位会话（T6 消费）。
// 摘要派生失败时返回空串：装配期密钥缺失已 fail-closed，运行期不会进入此路径。
func (s *Service) RefDigest(ref string) string {
	digest, err := s.store.SessionRefDigest(ref)
	if err != nil {
		return ""
	}
	return digest
}

// orderIDOrZero 解包绑定订单 ID；未绑定时返回 0，供事件字段使用。
func orderIDOrZero(orderID *uint) uint {
	if orderID == nil {
		return 0
	}
	return *orderID
}

// MaskAccountID 脱敏账号 ID：保留前三位加掩码；不足三位保留首字符；空值返回占位。
func MaskAccountID(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return "***"
	}
	if len(accountID) >= 3 {
		return accountID[:3] + "***"
	}
	return accountID[:1] + "***"
}

// newSessionRef 生成 256 位随机引用，base64url（Raw 无填充）编码，≥43 字符。
func newSessionRef() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
