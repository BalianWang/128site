package gormstore

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// eraseableSessionStates 允许擦除凭据的会话状态：终态 erased 不在集合内，
// 保证幂等擦除命中一行才推进。
var eraseableSessionStates = []string{
	string(gptdomain.SessionAttached),
	string(gptdomain.SessionConsumed),
	string(gptdomain.SessionExpired),
}

// SessionRefDigest 计算会话 ref 的带密钥 HMAC 摘要；明文 ref 不落库、不可反查。
// 索引密钥缺失时 fail-closed 返回错误，绝不以空索引放行身份比对。
func (s *Store) SessionRefDigest(ref string) (string, error) {
	if strings.TrimSpace(s.indexSecret) == "" {
		return "", errors.New("recharge session index secret missing")
	}
	return sessionHMAC(s.indexSecret+"|session-ref", strings.TrimSpace(ref)), nil
}

// SessionEmailIndex 计算会话邮箱的带密钥检索索引；邮箱先小写去空格。
// 与 ref 域派生密钥相互独立：同一输入在两个域下摘要互不可比。
func (s *Store) SessionEmailIndex(email string) (string, error) {
	if strings.TrimSpace(s.indexSecret) == "" {
		return "", errors.New("recharge session index secret missing")
	}
	return sessionHMAC(s.indexSecret+"|session-email", strings.ToLower(strings.TrimSpace(email))), nil
}

// sessionHMAC 按域分离串派生 HMAC-SHA256 密钥并计算摘要，hex 编码返回。
func sessionHMAC(domainKey, message string) string {
	sum := sha256.Sum256([]byte(domainKey))
	mac := hmac.New(sha256.New, sum[:])
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// CreateSession 在调用方事务内落库充值会话；PayloadCiphertext 是唯一密文列，
// 会话原文（accessToken / sessionToken）不落库、不设独立明文列。
func (s *Store) CreateSession(session *gptdomain.Session) error {
	if session == nil {
		return errors.New("recharge session is nil")
	}
	if err := s.db.Create(session).Error; err != nil {
		if isUniqueViolation(err) {
			return gptcontract.ErrSlotConflict
		}
		return err
	}
	return nil
}

// GetSessionByRefDigest 按 ref 带密钥摘要查询会话；不存在返回 (nil, nil)。
func (s *Store) GetSessionByRefDigest(refDigest string) (*gptdomain.Session, error) {
	var session gptdomain.Session
	err := s.db.Where("ref_digest = ?", strings.TrimSpace(refDigest)).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &session, nil
}

// GetSessionByOrderID 按绑定订单 ID 查询会话；不存在返回 (nil, nil)。
func (s *Store) GetSessionByOrderID(orderID uint) (*gptdomain.Session, error) {
	if orderID == 0 {
		return nil, nil
	}
	var session gptdomain.Session
	err := s.db.Where("order_id = ?", orderID).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &session, nil
}

// BindSessionToOrder 条件把会话绑定到订单：仅 attached 且尚未绑单可绑定。
// CAS 命中一行返回 true；状态不符或已绑单返回 (false, ErrSessionOrderConflict)。
func (s *Store) BindSessionToOrder(sessionID, orderID uint, now time.Time) (bool, error) {
	if sessionID == 0 || orderID == 0 {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Session{}).
		Where("id = ? AND state = ? AND order_id IS NULL", sessionID, string(gptdomain.SessionAttached)).
		Updates(map[string]any{
			"order_id":   orderID,
			"updated_at": now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, gptcontract.ErrSessionOrderConflict
	}
	return true, nil
}

// MarkSessionConsumed 标记会话已提交上游：清空密文、置 consumed 与 consumed_at。
// 仅 attached 可推进；条件不命中返回 (false, ErrSessionNotAttachable)。
func (s *Store) MarkSessionConsumed(sessionID uint, now time.Time) (bool, error) {
	if sessionID == 0 {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Session{}).
		Where("id = ? AND state = ?", sessionID, string(gptdomain.SessionAttached)).
		Updates(map[string]any{
			"payload_ciphertext": "",
			"state":              string(gptdomain.SessionConsumed),
			"consumed_at":        now,
			"updated_at":         now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, gptcontract.ErrSessionNotAttachable
	}
	return true, nil
}

// EraseSession 清空密文并置 erased，写 erased_at 与 erase_reason。
// 仅 attached / consumed / expired 可擦除；条件不命中返回 (false, ErrSessionNotAttachable)。
func (s *Store) EraseSession(sessionID uint, reason string, now time.Time) (bool, error) {
	if sessionID == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Session{}).
		Where("id = ? AND state IN ?", sessionID, eraseableSessionStates).
		Updates(map[string]any{
			"payload_ciphertext": "",
			"state":              string(gptdomain.SessionErased),
			"erased_at":          now,
			"erase_reason":       strings.TrimSpace(reason),
			"updated_at":         now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, gptcontract.ErrSessionNotAttachable
	}
	return true, nil
}

// ExpireSession TTL 到期回收：仅 attached/consumed 可命中，清空密文、置 expired、
// erase_reason=expired、erased_at=now；状态已并发变化返回 (false, nil)。
func (s *Store) ExpireSession(sessionID uint, now time.Time) (bool, error) {
	if sessionID == 0 {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Session{}).
		Where("id = ? AND state IN ?", sessionID, []string{
			string(gptdomain.SessionAttached),
			string(gptdomain.SessionConsumed),
		}).
		Updates(map[string]any{
			"payload_ciphertext": "",
			"state":              string(gptdomain.SessionExpired),
			"erase_reason":       gptdomain.EraseReasonExpired,
			"erased_at":          now,
			"updated_at":         now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// EraseSessionByOrderID 按绑定订单 ID 擦除会话凭据：清空密文、置 erased、写 erased_at
// 与 erase_reason。未绑定 / 已终态（并发已擦除等）幂等返回 (false, nil)，不视为失败；
// 只有数据库错误返回 error。语义与按 sessionID 的 EraseSession 不同（后者 miss 返
// ErrSessionNotAttachable）。
func (s *Store) EraseSessionByOrderID(orderID uint, reason string, now time.Time) (bool, error) {
	if orderID == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Session{}).
		Where("order_id = ? AND state IN ?", orderID, eraseableSessionStates).
		Updates(map[string]any{
			"payload_ciphertext": "",
			"state":              string(gptdomain.SessionErased),
			"erased_at":          now,
			"erase_reason":       strings.TrimSpace(reason),
			"updated_at":         now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		// miss / 终态：幂等 no-op，不算失败，调用方不告警。
		return false, nil
	}
	return true, nil
}

// SupersedeSessionForOrder 释放目标订单旧会话绑单，给补交的新行腾出 1:1 绑定位：
// 旧行未擦除（attached / consumed）时按 superseded 擦除（清密文、置 erased、写 erased_at），
// 已擦除 / 已到期终态行只释放 order_id；未命中返回 (false, nil)。
func (s *Store) SupersedeSessionForOrder(orderID uint, now time.Time) (bool, error) {
	if orderID == 0 {
		return false, nil
	}
	var session gptdomain.Session
	if err := s.db.Where("order_id = ?", orderID).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if session.State == gptdomain.SessionAttached || session.State == gptdomain.SessionConsumed {
		result := s.db.Model(&gptdomain.Session{}).
			Where("id = ? AND state IN ?", session.ID, []string{
				string(gptdomain.SessionAttached),
				string(gptdomain.SessionConsumed),
			}).
			Updates(map[string]any{
				"payload_ciphertext": "",
				"state":              string(gptdomain.SessionErased),
				"erased_at":          now,
				"erase_reason":       gptdomain.EraseReasonSuperseded,
				"order_id":           nil,
				"updated_at":         now,
			})
		if result.Error != nil {
			return false, result.Error
		}
		if result.RowsAffected != 1 {
			return false, nil
		}
		return true, nil
	}
	// 已擦除 / 已到期终态行：密文早已清空，只释放绑单位，不覆盖既有擦除原因。
	result := s.db.Model(&gptdomain.Session{}).
		Where("id = ?", session.ID).
		Update("order_id", nil)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ListSessionsByOrderIDs 按父订单 ID 批量回读会话行；供后台列表对齐脱敏事实。
// 空入参返回 nil，不做任何查询。
func (s *Store) ListSessionsByOrderIDs(orderIDs []uint) ([]*gptdomain.Session, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	var sessions []*gptdomain.Session
	err := s.db.Where("order_id IN ?", orderIDs).Find(&sessions).Error
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

// ListExpiredSessions 列出 attached / consumed 且已到期的会话，按主键升序、afterID 之后分页。
// 已擦除 / 已到期终态（expired）不在扫描集合内。
func (s *Store) ListExpiredSessions(now time.Time, afterID uint, limit int) ([]*gptdomain.Session, error) {
	var sessions []*gptdomain.Session
	err := s.db.Where("id > ? AND state IN ? AND expires_at <= ?", afterID,
		[]string{string(gptdomain.SessionAttached), string(gptdomain.SessionConsumed)}, now).
		Order("id ASC").Limit(limit).Find(&sessions).Error
	return sessions, err
}
