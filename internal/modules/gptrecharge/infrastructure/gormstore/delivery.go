package gormstore

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// settleInFlightStatuses 允许进入成功落账的在途任务状态（processing / verification）。
var settleInFlightStatuses = []string{
	string(gptdomain.StatusProcessing),
	string(gptdomain.StatusVerification),
}

// reviewInFlightStatuses 允许转人工复核的在途状态（processing / verification）。
var reviewInFlightStatuses = []string{
	string(gptdomain.StatusProcessing),
	string(gptdomain.StatusVerification),
}

// Settle 在上游确认成功后同一事务内完成落账：复核实收归属、状态 / 代次 / UUID / 持卡
// 与唯一交付，核销一张预留内部卡，写唯一安全交付，同步父子单并把任务推进到 succeeded。
// 终态、代次 / 版本 / 状态 / 冻结 / UUID 不符或前置事实不满足时返回 (false, nil)；
// 不重复核销、不重复交付。
func (s *Store) Settle(taskID uint, expectedVersion uint64, attemptNo int, result gptcontract.Result, now time.Time) (bool, error) {
	if taskID == 0 {
		return false, nil
	}
	now = now.UTC()
	settled := false
	// 落账事实只从成功路径带出，供事务提交后打结构化日志（事务回滚时保持零值，
	// 不产生误导性的成功记录）。
	var settledOrderNo string
	var settledReceiptID, settledCardID, settledFulfillmentID uint

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, taskID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		// 代次、版本、在途状态、冻结与 UUID 复核；旧回包 / 终态 / 冻结任务一律不落账。
		if task.Version != expectedVersion || task.AttemptNo != attemptNo {
			return nil
		}
		if task.Status != gptdomain.StatusProcessing && task.Status != gptdomain.StatusVerification {
			return nil
		}
		if task.FrozenReason != "" {
			return nil
		}
		if task.UpstreamUUID == nil || strings.TrimSpace(*task.UpstreamUUID) == "" ||
			strings.TrimSpace(*task.UpstreamUUID) != strings.TrimSpace(result.UpstreamUUID) {
			return nil
		}
		// 六条件之三、四：上游必须明确成功且支付已确认。IsDeliverable() 为真之后在事务内
		// 再复核一遍，绕过应用层直接调用落账事务同样不得核销 / 落交付。
		if strings.TrimSpace(result.Status) != gptcontract.MerchantStatusSuccess || !result.PaymentConfirmed {
			return nil
		}
		if task.ParentOrderID == nil || task.ChildOrderID == 0 {
			return nil
		}

		// 实收必须已归属本父单；异常款（迟到 / 重复 / 金额差异）不得按成功落账。
		receipt, err := attributedReceipt(tx, *task.ParentOrderID)
		if err != nil {
			return err
		}
		if receipt == nil {
			return nil
		}

		// 锁父单 / 子单并复核用途与父子关系。
		var parent orderdomain.Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&parent, *task.ParentOrderID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		var child orderdomain.Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&child, task.ChildOrderID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if parent.ParentID != nil || parent.BizType != constants.FulfillmentTypeGPTRecharge {
			return nil
		}
		if child.ParentID == nil || *child.ParentID != parent.ID ||
			child.BizType != constants.FulfillmentTypeGPTRecharge {
			return nil
		}
		// 退款互斥：父 / 子单已退款或部分退款一律拒绝落账；收款行存在在途退款认领
		// （refund_pending）同样拒绝，不放卡、不写交付。
		if isRefundedOrderStatus(parent.Status) || isRefundedOrderStatus(child.Status) ||
			gptcontract.InFlightRefund(receipt) {
			return nil
		}

		var items []orderdomain.OrderItem
		if err := tx.Where("order_id = ?", child.ID).Find(&items).Error; err != nil {
			return err
		}
		if len(items) != 1 {
			return nil
		}
		item := items[0]
		if item.FulfillmentType != constants.FulfillmentTypeGPTRecharge || item.Quantity != 1 {
			return nil
		}

		// 唯一交付：已存在交付记录即视为重复回包，不再写第二次、不再核销。
		var existing fulfillmentdomain.Fulfillment
		err = tx.Where("deleted_at IS NULL AND order_id = ?", child.ID).First(&existing).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// 预留卡复核：恰好一张**可外发**卡、绑本子单、处于预留态、用途与 SKU 与订单项一致，
		// 随后核销。隔离卡不可外发，因此这里必须用可发视角；隔离卡是否占着子单由关单/退款路径
		// 用完整预留关系处置（缺陷 N14）。身份与 SKU 断言在事务内显式完成，不只依赖
		// FinishRecharge 的条件更新，也不把一致性责任推给应用层。
		rechargeSecrets := cardsecretgormstore.NewRechargeStore(tx)
		cards, err := rechargeSecrets.ListReleasableReservedByChildOrderID(child.ID)
		if err != nil {
			return err
		}
		if len(cards) != 1 {
			return nil
		}
		card := cards[0]
		if card.OrderID == nil || *card.OrderID != child.ID ||
			card.Status != cardsecretdomain.StatusReserved ||
			card.Purpose != cardsecretdomain.PurposeRecharge ||
			card.SKUID != item.SKUID {
			return nil
		}
		if err := rechargeSecrets.FinishRecharge(card.ID, item.SKUID, child.ID, true, now); err != nil {
			return err
		}

		// 写唯一安全交付；交付内容只放脱敏上游引用，不落 CDK 或完整登录凭据。
		record := &fulfillmentdomain.Fulfillment{
			OrderID:     child.ID,
			Type:        constants.FulfillmentTypeGPTRecharge,
			Status:      constants.FulfillmentStatusDelivered,
			Payload:     fmt.Sprintf("上游订阅已确认（订单 %s）", strings.TrimSpace(result.UpstreamUUID)),
			DeliveredAt: &now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(record).Error; err != nil {
			return err
		}
		settledOrderNo = strings.TrimSpace(parent.OrderNo)
		settledReceiptID = receipt.ID
		settledCardID = card.ID
		settledFulfillmentID = record.ID

		// 父子单同步：子单完成，父单按子单汇总（复用既有状态汇总语义）。
		if err := tx.Model(&orderdomain.Order{}).Where("id = ?", child.ID).
			Updates(map[string]any{"status": constants.OrderStatusCompleted, "updated_at": now}).Error; err != nil {
			return err
		}
		var children []orderdomain.Order
		if err := tx.Where("parent_id = ?", parent.ID).Find(&children).Error; err != nil {
			return err
		}
		if parentStatus := orderdomain.CalcParentStatus(children, parent.Status); parentStatus != "" && parentStatus != parent.Status {
			if err := tx.Model(&orderdomain.Order{}).Where("id = ?", parent.ID).
				Updates(map[string]any{"status": parentStatus, "updated_at": now}).Error; err != nil {
				return err
			}
		}

		// 任务 CAS 推进到 succeeded；版本 / 状态不命中即整体不生效。
		claim := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status IN ? AND deleted_at IS NULL AND frozen_reason = ?",
				taskID, expectedVersion, settleInFlightStatuses, "").
			Updates(map[string]any{
				"status":         string(gptdomain.StatusSucceeded),
				"version":        expectedVersion + 1,
				"reason":         "",
				"frozen_reason":  "",
				"next_action_at": nil,
				"updated_at":     now,
			})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			// 卡已核销、交付已写、父子单已推进，此时任务 CAS 未命中说明并发已改变
			// 版本 / 状态或置了冻结：必须以错误结束事务整体回滚，禁止部分提交后按
			// "未命中" 静默返回（否则外层报冲突而库里已核销卡 + 已写交付）。
			return gptcontract.ErrSettleConflict
		}

		dedupKey := fmt.Sprintf("settle:%d:%d", taskID, attemptNo)
		event := gptdomain.Event{
			TaskID:      taskID,
			AttemptNo:   attemptNo,
			Event:       string(gptdomain.StatusSucceeded),
			FromStatus:  task.Status,
			ToStatus:    gptdomain.StatusSucceeded,
			Operator:    "worker",
			EvidenceRef: gptcontract.EvidenceMerchantQuery,
			DedupKey:    &dedupKey,
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		settled = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if settled {
		logger.Infow("gpt_recharge_settled",
			"order_no", settledOrderNo,
			"task_id", taskID,
			"attempt_no", attemptNo,
			"receipt_id", settledReceiptID,
			"card_id", settledCardID,
			"fulfillment_id", settledFulfillmentID,
			"upstream_uuid", strings.TrimSpace(result.UpstreamUUID),
		)
	}
	return settled, nil
}

// MarkReviewAfterQuery 把 processing / verification 任务按上游查询结果冻结到
// manual_review，保留脱敏证据；版本 / 状态 / 冻结不匹配返回 (false, nil)。
func (s *Store) MarkReviewAfterQuery(id uint, expectedVersion uint64, attemptNo int, reason, evidenceRef string, now time.Time) (bool, error) {
	if id == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	now = now.UTC()
	marked := false

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if !gptdomain.CanTransition(task.Status, gptdomain.StatusManualReview) {
			return nil
		}

		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status IN ? AND deleted_at IS NULL AND frozen_reason = ?",
				id, expectedVersion, attemptNo, reviewInFlightStatuses, "").
			Updates(map[string]any{
				"status":         string(gptdomain.StatusManualReview),
				"version":        expectedVersion + 1,
				"reason":         reason,
				"frozen_reason":  reason,
				"next_action_at": nil,
				"updated_at":     now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		dedupKey := fmt.Sprintf("review:%d:%d:%s", id, attemptNo, reason)
		event := gptdomain.Event{
			TaskID:      id,
			AttemptNo:   attemptNo,
			Event:       string(gptdomain.StatusManualReview),
			FromStatus:  task.Status,
			ToStatus:    gptdomain.StatusManualReview,
			Operator:    "worker",
			EvidenceRef: evidenceRef,
			DedupKey:    &dedupKey,
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		marked = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return marked, nil
}

// attributedReceipt 事务内按履约父单查询已归属实收；不存在返回 (nil, nil)。
func attributedReceipt(tx *gorm.DB, fulfillmentOrderID uint) (*gptdomain.Receipt, error) {
	if fulfillmentOrderID == 0 {
		return nil, nil
	}
	var receipt gptdomain.Receipt
	err := tx.Where("fulfillment_order_id = ? AND disposition = ? AND deleted_at IS NULL",
		fulfillmentOrderID, gptdomain.ReceiptDispositionAttributed).
		First(&receipt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

// isRefundedOrderStatus 已退款 / 部分退款状态；落账事务的退款互斥白名单。
func isRefundedOrderStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case constants.OrderStatusRefunded, constants.OrderStatusPartiallyRefunded:
		return true
	}
	return false
}
