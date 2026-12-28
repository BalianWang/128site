package gormstore

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/crypto"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/jackc/pgx/v5/pgconn"

	"gorm.io/gorm"
)

// Keys 是充值仓储的两把独立持久化密钥：AES 主密钥加密联系方式密文，
// 联系索引 HMAC 派生检索索引；找回码摘要密钥只在访问应用层使用。
type Keys struct {
	AESSecret   string
	IndexSecret string
}

// Configured 报告两把密钥是否都已配置。缺任一把时仓储无法写入联系方式字段，
// 装配方据此决定是否把充值仓储接入订单事务（缺陷 09）。
func (k Keys) Configured() bool {
	return strings.TrimSpace(k.AESSecret) != "" && strings.TrimSpace(k.IndexSecret) != ""
}

// Store 是充值领域持久化端口的 GORM 实现。
type Store struct {
	db          *gorm.DB
	secret      string
	indexSecret string
	aesKey      []byte
	indexKey    []byte
}

var _ contract.Store = (*Store)(nil)

// New 基于给定数据库句柄创建充值仓储；句柄可以是全局连接或事务句柄。
// secret 用于联系方式加密与带密钥索引；缺省时仓储不写入联系方式字段。
// 生产装配请使用 NewWithKeys 传入相互独立的两把密钥。
func New(db *gorm.DB, secret ...string) *Store {
	s := &Store{db: db}
	if len(secret) > 0 {
		s.secret = strings.TrimSpace(secret[0])
		s.indexSecret = s.secret
		s.aesKey = crypto.DeriveKey(s.secret)
		sum := sha256.Sum256([]byte(s.secret + "|contact-index"))
		s.indexKey = sum[:]
	}
	return s
}

// NewWithKeys 用相互独立的 AES 主密钥与联系索引密钥创建仓储；
// 密钥分别派生，支持独立轮换。
func NewWithKeys(db *gorm.DB, keys Keys) *Store {
	aesSecret := strings.TrimSpace(keys.AESSecret)
	indexSecret := strings.TrimSpace(keys.IndexSecret)
	s := &Store{db: db, secret: aesSecret, indexSecret: indexSecret}
	if aesSecret != "" {
		s.aesKey = crypto.DeriveKey(aesSecret)
	}
	if indexSecret != "" {
		sum := sha256.Sum256([]byte(indexSecret + "|contact-index"))
		s.indexKey = sum[:]
	}
	return s
}

// DB 返回底层数据库句柄，仅供测试与装配期只读校验使用。
func (s *Store) DB() *gorm.DB { return s.db }

// BindTx 将充值端口绑定到调用方已打开的事务，不向应用层暴露具体类型。
func (s *Store) BindTx(tx *gorm.DB) contract.Store {
	if tx == nil {
		return s
	}
	return &Store{db: tx, secret: s.secret, indexSecret: s.indexSecret, aesKey: s.aesKey, indexKey: s.indexKey}
}

// Claim 在同一事务内完成状态条件更新与事件追加：先按版本与当前状态
// 条件更新，受影响行数必须恰好为 1，随后追加事件；任一步失败整体回滚。
func (s *Store) Claim(id uint, version uint64, from, to domain.Status, now time.Time) (bool, error) {
	if !domain.CanTransition(from, to) {
		return false, nil
	}

	claimed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task domain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		updates := map[string]any{
			"status":     string(to),
			"version":    version + 1,
			"updated_at": now,
		}
		// 关单查证结论不明打的复核标记是临时止损信号，不是业务冻结：权威证据到达、
		// 任务被认领进入履约时必须在同一个 CAS 内清掉，否则残留原因会同时挡住排队扫描、
		// 提交闸门、退款白名单与买家动作，让「钱已收」的单永久占卡（复审 C-1）。
		// 只认这一个令牌；真实业务冻结（结果冲突、上游拒绝等）不因认领被清除。
		clearedTransient := false
		if task.FrozenReason == contract.FreezeReasonRecheckInconclusive && to != domain.StatusPendingPayment {
			updates["frozen_reason"] = ""
			updates["reason"] = ""
			clearedTransient = true
		}

		result := tx.Model(&domain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL", id, version, string(from)).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		event := domain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      string(to),
			FromStatus: from,
			ToStatus:   to,
			At:         now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		if clearedTransient {
			// 清标记必须留痕：事后能解释「这张待付单原本被查证不明标记过，实收到达后放行」。
			cleared := domain.Event{
				TaskID:      id,
				AttemptNo:   task.AttemptNo,
				Event:       contract.RecheckFlagClearedEvent,
				FromStatus:  from,
				ToStatus:    to,
				Operator:    "system",
				EvidenceRef: contract.FreezeReasonRecheckInconclusive,
				At:          now,
			}
			if err := tx.Create(&cleared).Error; err != nil {
				return err
			}
		}

		claimed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// CreateTask 在调用方事务内落库任务。临时明文 Contact 在落库前加密为密文与索引。
func (s *Store) CreateTask(task *domain.Task) error {
	if task == nil {
		return errors.New("recharge task is nil")
	}
	if strings.TrimSpace(task.Contact) != "" {
		if len(s.aesKey) == 0 {
			return errors.New("recharge contact encryption key missing")
		}
		ciphertext, err := crypto.Encrypt(s.aesKey, strings.TrimSpace(task.Contact))
		if err != nil {
			return err
		}
		index, err := s.ContactIndex(task.Contact)
		if err != nil {
			return err
		}
		task.ContactCiphertext = ciphertext
		task.ContactIndex = index
	}
	task.Contact = ""
	if err := s.db.Create(task).Error; err != nil {
		if isUniqueViolation(err) {
			return contract.ErrSlotConflict
		}
		return err
	}
	return nil
}

// ContactIndex 计算联系方式的带密钥 HMAC 检索索引：下单回放只比对索引，不落明文、
// 不反查。索引密钥缺失时返回错误，由调用方按 fail-closed 拒绝（缺陷 23）。
func (s *Store) ContactIndex(contact string) (string, error) {
	if len(s.indexKey) == 0 {
		return "", errors.New("recharge contact index key missing")
	}
	return s.contactIndex(contact), nil
}

// contactIndex 计算联系方式的带密钥 HMAC 检索索引；不做可逆反查。
func (s *Store) contactIndex(contact string) string {
	mac := hmac.New(sha256.New, s.indexKey)
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(contact))))
	return hex.EncodeToString(mac.Sum(nil))
}

// isUniqueViolation 识别跨方言唯一索引冲突（PG 23505 / MySQL 1062 / SQLite UNIQUE 约束）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") ||
		strings.Contains(message, "duplicate entry") ||
		strings.Contains(message, "duplicate key")
}

// GetTaskByRequestKey 按站点 + 请求键查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByRequestKey(tenantID, requestKey string) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND tenant_id = ? AND request_key = ?", tenantID, requestKey).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTaskByPendingSlot 按站点 + 占位摘要查询在途任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByPendingSlot(tenantID, slot string) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND tenant_id = ? AND pending_slot = ?", tenantID, slot).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTaskByChildOrderID 按子订单 ID 查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByChildOrderID(childID uint) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND child_order_id = ?", childID).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// ClearPendingSlot 条件清空未付占位摘要。
func (s *Store) ClearPendingSlot(id uint, now time.Time) error {
	if id == 0 {
		return nil
	}
	result := s.db.Model(&domain.Task{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]interface{}{
			"pending_slot": nil,
			"updated_at":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge task slot clear failed")
	}
	return nil
}
