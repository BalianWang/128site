package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
)

// ExpireSweepResult 是一轮过期待支付父单扫描的计数与容量信号。
// Scanned 是 SQL 粗筛返回并进入应用层处理的候选数，不代表其中所有订单都已过期。
type ExpireSweepResult struct {
	Scanned   int
	Canceled  int
	Skipped   int
	Failed    int
	Batches   int
	Truncated bool
}

const (
	expireSweepBatchSize  = 100
	expireSweepMaxBatches = 10
)

// SweepExpiredPendingOrders 分批处理 SQL 粗筛出的待支付父单。
//
// 容量边界：每轮都从 afterID=0 重新开始，游标只在本轮内存中推进、不跨轮持久化；
// ListExpiredPendingParentOrders 也不按 expires_at 过滤，未来到期的 pending 父单同样占额度。
// 若长期未到期的 pending 父单超过单轮 1000 笔，低 ID 的未来到期单可能占满全部批次，
// 高 ID 的真实过期单会长期无法在这一轮被处理。Truncated=true 只表示达到 10 批上限且
// 最后一批仍有 100 条，是单轮触达容量上限的信号；恰好 1000 条且没有剩余数据时也会为 true，
// 因此不能据此证明仍有未处理数据，更不能理解为下一轮会自动跳过前缀继续扫描。
// 后续需要评估增加时间段粗筛（并同步修订 Task 2 测试与“未来到期单计入 Skipped”的断言）、
// 增加 (status, parent_id, expires_at, id) 复合索引，或持久化扫描游标。
//
// 并发取消竞争中，CancelExpiredOrder 返回 ErrOrderCancelNotAllowed 表示订单已被延迟任务、
// 支付回调或另一轮扫描处理，属于幂等竞争，计入 Skipped 而非 Failed，也不触发部分失败哨兵。
// 其他单条错误只记录该订单并继续处理同批剩余订单；批次查询错误和上下文取消会提前结束本轮。
func (s *OrderService) SweepExpiredPendingOrders(ctx context.Context) (ExpireSweepResult, error) {
	result := ExpireSweepResult{}
	logger.Infow("order_expire_sweep_start",
		"batch_size", expireSweepBatchSize,
		"max_batches", expireSweepMaxBatches,
	)
	defer func() {
		logger.Infow("order_expire_sweep_finish",
			"scanned", result.Scanned,
			"canceled", result.Canceled,
			"skipped", result.Skipped,
			"failed", result.Failed,
			"batches", result.Batches,
			"truncated", result.Truncated,
		)
	}()

	var cursor uint
	lastBatchFull := false
	for batch := 0; batch < expireSweepMaxBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		ids, err := s.orderStore.ListExpiredPendingParentOrders(cursor, expireSweepBatchSize)
		if err != nil {
			logger.Errorw("order_expire_sweep_list_failed", "error", err)
			return result, err
		}
		result.Batches++
		lastBatchFull = len(ids) == expireSweepBatchSize

		for _, orderID := range ids {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			result.Scanned++

			order, cancelErr := s.CancelExpiredOrder(ctx, orderID)
			switch {
			case cancelErr == nil && order != nil && order.Status == constants.OrderStatusCanceled:
				result.Canceled++
			case cancelErr == nil:
				// 未到期、非待支付或充值单等场景下，CancelExpiredOrder 返回原订单且无错误。
				result.Skipped++
			case errors.Is(cancelErr, ErrOrderCancelNotAllowed):
				result.Skipped++
			default:
				result.Failed++
				logger.Errorw("order_expire_sweep_cancel_failed",
					"order_id", orderID,
					"error", cancelErr,
				)
			}
		}

		if len(ids) == 0 {
			lastBatchFull = false
			break
		}
		cursor = ids[len(ids)-1]
		if len(ids) < expireSweepBatchSize {
			break
		}
	}

	if result.Batches == expireSweepMaxBatches && lastBatchFull {
		result.Truncated = true
	}

	if result.Failed > 0 {
		return result, fmt.Errorf("%w: %d order(s) failed", ErrExpireSweepPartialFailure, result.Failed)
	}
	return result, nil
}

// cancelOrderWithChildren 取消父订单并级联子订单。source 记录取消来源（expired/buyer/admin/system），
// 充值专用单在锁内转入 cancelRechargeOrderInTx，不写 cancel_source（P1 排除）。
func (s *OrderService) cancelOrderWithChildren(order *orderdomain.Order, rollbackCoupon bool, source string) error {
	if order == nil {
		return ErrOrderNotFound
	}
	now := time.Now()
	err := s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		orderStore := tx.Orders()
		productRepo := tx.Products()
		productSKURepo := tx.ProductSKUs()
		// 事务内加锁复核状态，避免与并发的支付回调竞争
		locked, err := orderStore.GetByIDForUpdate(order.ID)
		if err != nil {
			return ErrOrderFetchFailed
		}
		if locked == nil {
			return ErrOrderNotFound
		}
		if locked.BizType == constants.FulfillmentTypeGPTRecharge {
			return s.cancelRechargeOrderInTx(tx, locked, now)
		}
		// 只有未支付订单可以取消：已支付订单取消会退回钱包、释放已消耗库存，必须走退款流程
		if locked.Status != order.Status || locked.Status != constants.OrderStatusPendingPayment {
			return ErrOrderCancelNotAllowed
		}
		updates := map[string]interface{}{
			"canceled_at":   now,
			"updated_at":    now,
			"cancel_source": source,
		}
		if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusCanceled, updates); err != nil {
			return ErrOrderUpdateFailed
		}
		for _, child := range order.Children {
			if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusCanceled, updates); err != nil {
				return ErrOrderUpdateFailed
			}
		}
		secretRepo := tx.CardSecrets()
		if len(order.Children) > 0 {
			for _, child := range order.Children {
				if _, err := secretRepo.ReleaseByOrder(child.ID); err != nil {
					return err
				}
			}
		} else {
			if _, err := secretRepo.ReleaseByOrder(order.ID); err != nil {
				return err
			}
		}
		if len(order.Children) > 0 {
			for _, child := range order.Children {
				if err := releaseManualStockByItems(productRepo, productSKURepo, child.Items); err != nil {
					return err
				}
			}
		} else {
			if err := releaseManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
				return err
			}
		}

		if rollbackCoupon {
			couponRepo := tx.Coupons()
			usageRepo := tx.CouponUsages()
			usages, err := usageRepo.ListByOrderID(order.ID)
			if err != nil {
				return err
			}
			if len(usages) > 0 {
				if err := usageRepo.DeleteByOrderID(order.ID); err != nil {
					return err
				}
				counts := make(map[uint]int)
				for _, usage := range usages {
					counts[usage.CouponID]++
				}
				for couponID, count := range counts {
					if count <= 0 {
						continue
					}
					if err := couponRepo.DecrementUsedCount(couponID, count); err != nil {
						return err
					}
				}
			}
		}
		if s.walletService != nil {
			if _, err := ReleaseWalletBalance(s.walletService, tx, order, constants.WalletTxnTypeOrderRefund, "订单取消退回余额"); err != nil {
				return err
			}
		}
		orderIDs := []uint{order.ID}
		for _, child := range order.Children {
			if child.ID > 0 {
				orderIDs = append(orderIDs, child.ID)
			}
		}
		if _, err := tx.ExpirePendingPaymentsByOrderIDs(orderIDs, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	order.Status = constants.OrderStatusCanceled
	order.CanceledAt = &now
	order.UpdatedAt = now
	for i := range order.Children {
		order.Children[i].Status = constants.OrderStatusCanceled
		order.Children[i].CanceledAt = &now
		order.Children[i].UpdatedAt = now
	}
	// 充值单在事务前部已转入 cancelRechargeOrderInTx 并提前返回，其 cancel_source 不写库；
	// 公共尾部仅对普通订单同步内存来源，避免数据库空串与内存对象不一致。
	if order.BizType != constants.FulfillmentTypeGPTRecharge {
		order.CancelSource = source
		for i := range order.Children {
			order.Children[i].CancelSource = source
		}
	}
	return nil
}

// cancelRechargeOrderInTx 专用充值关单：锁内复核用途一致性，释放确切预占卡、
// 清空占位并关闭任务。任何用途/父子/套餐/数量不一致都冻结回滚，不做普通发货或人工重开。
func (s *OrderService) cancelRechargeOrderInTx(tx ordercontract.Transaction, parent *orderdomain.Order, now time.Time) error {
	if parent == nil {
		return ErrOrderNotFound
	}
	rechargePort, ok := any(tx).(gptcontract.RechargeTx)
	if !ok {
		return ErrRechargeTxAdapterMissing
	}
	rechargeStore := rechargePort.Recharge()
	secretsPort, ok := any(tx).(rechargeSecretsTx)
	if !ok {
		return ErrRechargeTxAdapterMissing
	}
	rechargeSecrets := secretsPort.RechargeSecrets()

	orderStore := tx.Orders()
	if parent.Status != constants.OrderStatusPendingPayment {
		return ErrOrderCancelNotAllowed
	}

	// 锁后重载子单与订单项，禁止用锁前预加载的明细做最终判断。
	children, err := orderStore.ListChildren(parent.ID)
	if err != nil {
		return ErrOrderFetchFailed
	}
	if len(children) != 1 {
		return ErrRechargeFrozen
	}
	lockedChild, err := orderStore.GetByIDForUpdate(children[0].ID)
	if err != nil {
		return ErrOrderFetchFailed
	}
	if lockedChild == nil || lockedChild.ParentID == nil || *lockedChild.ParentID != parent.ID {
		return ErrRechargeFrozen
	}
	items, err := orderStore.ListItemsByOrderID(lockedChild.ID)
	if err != nil {
		return err
	}
	if parent.BizType != constants.FulfillmentTypeGPTRecharge || lockedChild.BizType != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeFrozen
	}
	// 关单是存量核对：只用订单自己的明细快照（单品、已选 SKU、数量 1、用途一致）
	// 判断资格。当前可售配置（是否上架、后台是否换了充值商品）只限制新售，不能把
	// 历史单永久卡在待付、让预占卡释放不了（缺陷 N12）。
	if len(items) != 1 || items[0].SKUID == 0 || items[0].Quantity != 1 {
		return ErrRechargeFrozen
	}
	if items[0].FulfillmentType != constants.FulfillmentTypeGPTRecharge {
		return ErrRechargeFrozen
	}

	// 任务必须存在且处于未付状态；终态任务冻结，禁止普通重开。
	task, err := rechargeStore.GetTaskByChildOrderID(lockedChild.ID)
	if err != nil {
		return err
	}
	if task == nil {
		return ErrRechargeTaskMissing
	}
	if task.Status != gptdomain.StatusPendingPayment {
		return ErrRechargeFrozen
	}

	claimed, err := rechargeStore.Claim(task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusClosed, now)
	if err != nil {
		return err
	}
	if !claimed {
		return ErrRechargeFrozen
	}
	if err := rechargeStore.ClearPendingSlot(task.ID, now); err != nil {
		return err
	}

	// 释放确切的预占卡：按子单 + reserved 复核**完整**预留关系（含隔离卡），必须恰好
	// 一张且与订单项一致。隔离卡被隐藏会零张回滚、或在"隔离 + 正常"时把两张误判成
	// 唯一一张（缺陷 N14）；释放走 FinishRecharge 回 available 但保留 quarantined_at，
	// 因此隔离卡仍不会被分配出去，处置依据不丢。
	reserved, err := rechargeSecrets.ListReservedByChildOrderID(lockedChild.ID)
	if err != nil {
		return err
	}
	if len(reserved) != 1 {
		return ErrRechargeFrozen
	}
	card := reserved[0]
	if card.ProductID != items[0].ProductID || card.SKUID != items[0].SKUID {
		return ErrRechargeFrozen
	}
	if err := rechargeSecrets.FinishRecharge(card.ID, items[0].SKUID, lockedChild.ID, false, now); err != nil {
		return err
	}

	updates := map[string]interface{}{"canceled_at": now, "updated_at": now}
	if err := orderStore.UpdateStatus(parent.ID, constants.OrderStatusCanceled, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	if err := orderStore.UpdateStatus(lockedChild.ID, constants.OrderStatusCanceled, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	// 驱动对"更新命中 0 行"的回报不一致（同值更新可能计 0 行），故不用影响行数判定，
	// 改为锁内重读后置状态：父子单必须都已 canceled，否则整笔回滚，避免留下
	// "任务已关、订单仍可支付"的错位。
	for _, orderID := range []uint{parent.ID, lockedChild.ID} {
		reloaded, err := orderStore.GetByIDForUpdate(orderID)
		if err != nil {
			return ErrOrderUpdateFailed
		}
		if reloaded == nil || reloaded.Status != constants.OrderStatusCanceled {
			return ErrOrderUpdateFailed
		}
	}
	orderIDs := []uint{parent.ID, lockedChild.ID}
	if _, err := tx.ExpirePendingPaymentsByOrderIDs(orderIDs, now); err != nil {
		return err
	}
	return nil
}

// eraseBoundRechargeSession 关单后尽力而为擦除绑定会话（买家取消 / 超时关闭善后）。
// 会话 1:1 绑定到父单（买家可见订单），直接按父单 ID 擦除；擦除是密文清理，失败只记
// session_erase_failed 日志，绝不回滚或阻断已提交的关单结果。
func (s *OrderService) eraseBoundRechargeSession(parentID uint, reason string) {
	if s.rechargeSessionEraser == nil || parentID == 0 {
		return
	}
	session, err := s.rechargeSessionEraser.GetSessionByOrderID(parentID)
	if err != nil {
		logger.Warnw("session_erase_failed",
			"order_id", parentID, "reason", reason, "error", err)
		return
	}
	if session == nil {
		return
	}
	ok, err := s.rechargeSessionEraser.EraseSessionByOrderID(parentID, reason, time.Now())
	if err != nil {
		logger.Warnw("session_erase_failed",
			"order_id", parentID, "reason", reason, "error", err)
		return
	}
	if !ok {
		return
	}
	logger.Infow("gpt_recharge_session_erased",
		"session_id", session.ID,
		"order_id", parentID,
		"reason", reason)
}

// CancelOrder 用户取消订单
func (s *OrderService) CancelOrder(orderID uint, userID uint) (*orderdomain.Order, error) {
	order, err := s.orderStore.GetByIDAndUser(orderID, userID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}
	if order.Status != constants.OrderStatusPendingPayment {
		return nil, ErrOrderCancelNotAllowed
	}
	// 未支付订单取消时同步回滚优惠券用量
	if err := s.cancelOrderWithChildren(order, true, constants.OrderCancelSourceBuyer); err != nil {
		if errors.Is(err, ErrOrderCancelNotAllowed) || errors.Is(err, ErrRechargeFrozen) {
			return nil, err
		}
		return nil, ErrOrderUpdateFailed
	}
	if order.BizType == constants.FulfillmentTypeGPTRecharge {
		s.eraseBoundRechargeSession(order.ID, gptdomain.EraseReasonBuyerDestroyed)
	}
	if s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_user"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

// UpdateOrderStatus 管理端更新订单状态
func (s *OrderService) UpdateOrderStatus(orderID uint, targetStatus string) (*orderdomain.Order, error) {
	order, err := s.orderStore.GetByID(orderID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}
	// 充值专用订单禁止走通用手改状态：付款 / 履约 / 关闭均由专用链路驱动，
	// 通用状态接口不得触发库存、交付或父子单副作用。
	if order.BizType == constants.FulfillmentTypeGPTRecharge {
		return nil, ErrOrderStatusInvalid
	}

	target := strings.TrimSpace(targetStatus)
	if target == "" {
		return nil, ErrOrderStatusInvalid
	}
	if order.Status == target {
		return order, nil
	}
	// “已支付”只能由钱包原子扣款或经过验签、金额校验的支付回调驱动。
	// 管理端通用状态接口不得绕过支付事实直接触发库存、累计消费和交付副作用。
	if target == constants.OrderStatusPaid {
		return nil, ErrOrderStatusInvalid
	}
	isParent := order.ParentID == nil && len(order.Children) > 0
	if isParent {
		switch target {
		case constants.OrderStatusCanceled:
			if order.Status != constants.OrderStatusPendingPayment {
				return nil, ErrOrderStatusInvalid
			}
			if err := s.cancelOrderWithChildren(order, true, constants.OrderCancelSourceAdmin); err != nil {
				return nil, ErrOrderUpdateFailed
			}
			if s.affiliateSvc != nil {
				if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_admin"); err != nil {
					logger.Warnw("affiliate_handle_order_canceled_failed",
						"order_id", order.ID,
						"error", err,
					)
				}
			}
			return order, nil
		case constants.OrderStatusCompleted:
			if !canCompleteParentOrder(order) {
				return nil, ErrOrderStatusInvalid
			}
			now := time.Now()
			err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
				return s.completeParentOrderInTx(tx, order, now)
			})
			if err != nil {
				if errors.Is(err, ErrOrderStatusInvalid) {
					return nil, ErrOrderStatusInvalid
				}
				return nil, ErrOrderUpdateFailed
			}
			order.Status = constants.OrderStatusCompleted
			order.UpdatedAt = now
			for i := range order.Children {
				if order.Children[i].Status == constants.OrderStatusDelivered {
					order.Children[i].Status = constants.OrderStatusCompleted
					order.Children[i].UpdatedAt = now
				}
			}
			if s.queueClient != nil {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, constants.OrderStatusCompleted); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", order.ID,
						"status", constants.OrderStatusCompleted,
						"error", err,
					)
				}
			}
			return order, nil
		case constants.OrderStatusPartiallyRefunded, constants.OrderStatusRefunded:
			now := time.Now()
			err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
				orderStore := tx.Orders()
				updates := map[string]interface{}{"updated_at": now}
				if err := orderStore.UpdateStatus(order.ID, target, updates); err != nil {
					return ErrOrderUpdateFailed
				}
				for _, child := range order.Children {
					if child.Status == target {
						continue
					}
					if !IsTransitionAllowed(child.Status, target) {
						return ErrOrderStatusInvalid
					}
					if err := orderStore.UpdateStatus(child.ID, target, updates); err != nil {
						return ErrOrderUpdateFailed
					}
				}
				return nil
			})
			if err != nil {
				if errors.Is(err, ErrOrderStatusInvalid) {
					return nil, ErrOrderStatusInvalid
				}
				return nil, ErrOrderUpdateFailed
			}
			order.Status = target
			order.UpdatedAt = now
			for i := range order.Children {
				order.Children[i].Status = target
				order.Children[i].UpdatedAt = now
			}
			if s.queueClient != nil {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, target); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", order.ID,
						"status", target,
						"error", err,
					)
				}
			}
			return order, nil
		default:
			return nil, ErrOrderStatusInvalid
		}
	}
	if !IsTransitionAllowed(order.Status, target) {
		return nil, ErrOrderStatusInvalid
	}
	// 子订单不能单独取消：父订单的钱包扣款与优惠券不会随之回滚，
	// 且父订单后续支付会把已取消的子订单重新置为已支付。取消须针对父订单。
	if target == constants.OrderStatusCanceled && order.ParentID != nil {
		return nil, ErrOrderStatusInvalid
	}

	now := time.Now()
	updates := map[string]interface{}{
		"updated_at": now,
	}
	if target == constants.OrderStatusCanceled {
		updates["canceled_at"] = now
		updates["cancel_source"] = constants.OrderCancelSourceAdmin
	}

	if target == constants.OrderStatusCanceled {
		err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
			return s.cancelSingleOrderInTx(tx, order, target, updates)
		})
	} else {
		err = s.orderStore.UpdateStatus(order.ID, target, updates)
	}
	if err != nil {
		return nil, ErrOrderUpdateFailed
	}
	if target == constants.OrderStatusCanceled && s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_admin"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	order.Status = target
	order.UpdatedAt = now
	if v, ok := updates["canceled_at"]; ok {
		if t, ok := v.(time.Time); ok {
			order.CanceledAt = &t
		}
	}
	if source, ok := updates["cancel_source"].(string); ok {
		order.CancelSource = source
	}
	if order.ParentID != nil {
		parentStatus, syncErr := SyncParentStatus(s.orderStore, *order.ParentID, now)
		if syncErr != nil {
			logger.Warnw("order_sync_parent_status_failed",
				"order_id", order.ID,
				"parent_order_id", *order.ParentID,
				"target_status", target,
				"error", syncErr,
			)
		} else if s.queueClient != nil {
			status := parentStatus
			if status == "" {
				status = target
			}
			if status != constants.OrderStatusCanceled {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, *order.ParentID, status); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", *order.ParentID,
						"status", status,
						"error", err,
					)
				}
			}
		}
	} else if s.queueClient != nil && target != constants.OrderStatusCanceled {
		if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, target); err != nil {
			logger.Warnw("order_enqueue_status_email_failed",
				"order_id", order.ID,
				"target_order_id", order.ID,
				"status", target,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

func (s *OrderService) completeParentOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if order == nil {
		return ErrOrderNotFound
	}
	orderStore := tx.Orders()
	updates := map[string]interface{}{"updated_at": now}
	if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusCompleted, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	for _, child := range order.Children {
		if child.Status == constants.OrderStatusCompleted {
			continue
		}
		if child.Status != constants.OrderStatusDelivered {
			return ErrOrderStatusInvalid
		}
		if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusCompleted, updates); err != nil {
			return ErrOrderUpdateFailed
		}
	}
	return nil
}

func (s *OrderService) cancelSingleOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, target string, updates map[string]interface{}) error {
	if order == nil {
		return ErrOrderNotFound
	}
	orderStore := tx.Orders()
	productRepo := tx.Products()
	productSKURepo := tx.ProductSKUs()
	if err := orderStore.UpdateStatus(order.ID, target, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	secretRepo := tx.CardSecrets()
	if _, err := secretRepo.ReleaseByOrder(order.ID); err != nil {
		return err
	}
	if err := releaseManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
		return err
	}
	if s.walletService != nil {
		if _, err := ReleaseWalletBalance(s.walletService, tx, order, constants.WalletTxnTypeOrderRefund, "订单取消退回余额"); err != nil {
			return err
		}
	}
	if target == constants.OrderStatusCanceled {
		expiredAt := time.Now()
		if v, ok := updates["canceled_at"]; ok {
			if t, ok := v.(time.Time); ok {
				expiredAt = t
			}
		}
		if _, err := tx.ExpirePendingPaymentsByOrderIDs([]uint{order.ID}, expiredAt); err != nil {
			return err
		}
	}
	return nil
}

// recheckOutcome 关单前网关查证结论三态：明确未付 / 已付 / 结论不明。
type recheckOutcome int

const (
	recheckUnpaid recheckOutcome = iota
	recheckPaid
	recheckInconclusive
)

// recheckRechargeExpiry 在写事务外按网关单号查证在途充值尝试。
//   - 已核实到账：返回刷新后的订单并跳过关单；
//   - 明确未付：返回 unpaid，调用方按原计划关单；
//   - 结论不明（超时 / 上游 5xx / 缺交易号等待核）：fail-closed，不关单、不放卡，
//     登记失败留痕并在连续失败达上限后打人工复核标记。
func (s *OrderService) recheckRechargeExpiry(ctx context.Context, order *orderdomain.Order) (*orderdomain.Order, recheckOutcome, error) {
	if order == nil || order.BizType != constants.FulfillmentTypeGPTRecharge || s.rechargeExpiryChecker == nil {
		return nil, recheckUnpaid, nil
	}
	paid, err := s.rechargeExpiryChecker.RecheckRechargeOrderPending(ctx, order.ID)
	if err != nil {
		s.recordRecheckFailure(order.ID, err)
		return nil, recheckInconclusive, ErrRecheckInconclusive
	}
	if !paid {
		return nil, recheckUnpaid, nil
	}
	refreshed, err := s.orderStore.GetByID(order.ID)
	if err != nil || refreshed == nil {
		// 已核到账但重载失败同样按结论不明处理：存储故障不得伪装成"未支付"放卡关单。
		return nil, recheckInconclusive, ErrOrderFetchFailed
	}
	return refreshed, recheckPaid, nil
}

// recordRecheckFailure 登记一次查证失败并在连续失败达上限后进入人工复核。留痕端口未
// 装配时只记结构化告警，fail-closed 结论不变；留痕写库失败不阻断关单决策（下一轮重试）。
func (s *OrderService) recordRecheckFailure(orderID uint, checkErr error) {
	if s.rechargeAuditor == nil {
		logger.Warnw("recharge_expiry_recheck_failed", "order_id", orderID, "error", checkErr)
		return
	}
	now := time.Now()
	consecutive, err := s.rechargeAuditor.RecordRecheckFailure(orderID, now)
	if err != nil {
		logger.Warnw("recheck_failure_ledger_failed", "order_id", orderID, "error", err)
		return
	}
	if consecutive < s.recheckFailureLimit {
		logger.Warnw("recharge_expiry_recheck_failed",
			"order_id", orderID, "consecutive", consecutive, "error", checkErr)
		return
	}
	escalated, err := s.rechargeAuditor.MarkRecheckReview(orderID, gptcontract.FreezeReasonRecheckInconclusive, now)
	if err != nil {
		logger.Warnw("recheck_review_mark_failed",
			"order_id", orderID, "consecutive", consecutive, "error", err)
		return
	}
	if escalated {
		logger.Errorw("recheck_inconclusive_escalated_review",
			"order_id", orderID, "consecutive", consecutive)
	} else {
		logger.Warnw("recharge_expiry_recheck_failed",
			"order_id", orderID, "consecutive", consecutive, "error", checkErr)
	}
}

// CancelExpiredOrder 超时取消订单
func (s *OrderService) CancelExpiredOrder(ctx context.Context, orderID uint) (*orderdomain.Order, error) {
	if orderID == 0 {
		return nil, ErrOrderNotFound
	}
	order, err := s.orderStore.GetByID(orderID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}
	if order.Status != constants.OrderStatusPendingPayment {
		return order, nil
	}
	if order.ExpiresAt == nil {
		return order, nil
	}
	now := time.Now()
	if order.ExpiresAt.After(now) {
		return order, nil
	}
	refreshed, outcome, err := s.recheckRechargeExpiry(ctx, order)
	if err != nil {
		return order, err
	}
	if outcome == recheckPaid {
		return refreshed, nil
	}
	if err := s.cancelOrderWithChildren(order, true, constants.OrderCancelSourceExpired); err != nil {
		return nil, err
	}
	if order.BizType == constants.FulfillmentTypeGPTRecharge {
		s.eraseBoundRechargeSession(order.ID, gptdomain.EraseReasonOrderCancelled)
	}
	if s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_expired_canceled"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

func canCompleteParentOrder(order *orderdomain.Order) bool {
	if order == nil {
		return false
	}
	if order.Status != constants.OrderStatusDelivered {
		return false
	}
	for _, child := range order.Children {
		if child.Status != constants.OrderStatusDelivered && child.Status != constants.OrderStatusCompleted {
			return false
		}
	}
	return true
}

func IsTransitionAllowed(current, target string) bool {
	if current == target {
		return true
	}
	nexts, ok := allowedTransitions[current]
	if !ok {
		return false
	}
	return nexts[target]
}

// ReopenCanceledOrderInTx 在调用方事务内把已取消（且从未支付）的父订单重开为待支付：
// 父子订单状态回到 pending_payment，并重新占用自动发货卡密与优惠券用量。
//
// 它只做"撤销取消"，不处理支付事实；调用方必须在同一事务内紧接着把订单标记为已支付。
// 卡密库存不足时返回 ErrCardSecretInsufficient，由事务整体回滚。
// 优惠券用量不重新校验上限：订单下单时已合规，客户也已付款，不能因为名额被后来者占满而拒绝履约。
func ReopenCanceledOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if tx == nil || order == nil {
		return ErrOrderNotFound
	}
	if order.ParentID != nil || order.PaidAt != nil || order.Status != constants.OrderStatusCanceled {
		return ErrOrderStatusInvalid
	}
	// 充值专用单禁止人工重开：任务已关闭、卡已释放，重开必须走专用履约路径。
	if order.BizType == constants.FulfillmentTypeGPTRecharge {
		return ErrOrderStatusInvalid
	}

	orderStore := tx.Orders()
	reopenUpdates := func() map[string]interface{} {
		return map[string]interface{}{"canceled_at": nil, "cancel_source": "", "updated_at": now}
	}
	if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusPendingPayment, reopenUpdates()); err != nil {
		return ErrOrderUpdateFailed
	}
	order.Status = constants.OrderStatusPendingPayment
	order.CanceledAt = nil
	order.CancelSource = ""
	order.UpdatedAt = now

	// 重新占用自动发货卡密与人工库存：取消时两者都已释放。
	// 人工库存必须在这里重新占用，否则随后 markOrderPaid 的 ConsumeManualStock 只看 locked 总量，
	// 会扣掉其他待支付订单占着的库存。库存不足时整体回滚。
	secretRepo := tx.CardSecrets()
	productRepo := tx.Products()
	productSKURepo := tx.ProductSKUs()
	if len(order.Children) > 0 {
		for idx := range order.Children {
			child := &order.Children[idx]
			if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusPendingPayment, reopenUpdates()); err != nil {
				return ErrOrderUpdateFailed
			}
			child.Status = constants.OrderStatusPendingPayment
			child.CanceledAt = nil
			child.CancelSource = ""
			child.UpdatedAt = now
			if err := reserveAutoSecretsByItems(secretRepo, child.ID, child.Items, now); err != nil {
				return err
			}
			if err := reserveManualStockByItems(productRepo, productSKURepo, child.Items); err != nil {
				return err
			}
		}
	} else {
		if err := reserveAutoSecretsByItems(secretRepo, order.ID, order.Items, now); err != nil {
			return err
		}
		if err := reserveManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
			return err
		}
	}

	return restoreCouponUsageInTx(tx, order, now)
}

// reserveAutoSecretsByItems 为自动发货订单项占用可用卡密。
// 先释放该订单名下残留的占用，避免与新占用叠加造成泄漏。
func reserveAutoSecretsByItems(secretRepo cardsecretcontract.Repository, ownerOrderID uint, items []orderdomain.OrderItem, now time.Time) error {
	if _, err := secretRepo.ReleaseByOrder(ownerOrderID); err != nil {
		return err
	}
	for _, item := range items {
		if strings.TrimSpace(item.FulfillmentType) != constants.FulfillmentTypeAuto {
			continue
		}
		if item.ProductID == 0 || item.Quantity <= 0 {
			continue
		}
		rows, err := secretRepo.ListAvailableByProductForUpdate(item.ProductID, item.SKUID, item.Quantity)
		if err != nil {
			return err
		}
		if len(rows) < item.Quantity {
			return ErrCardSecretInsufficient
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		affected, err := secretRepo.Reserve(ids, ownerOrderID, now)
		if err != nil {
			return err
		}
		if int(affected) != len(ids) {
			return ErrCardSecretInsufficient
		}
	}
	return nil
}

// restoreCouponUsageInTx 恢复取消订单时回滚掉的优惠券使用记录与计数。
// 已存在使用记录（例如单订单取消并未回滚优惠券）或优惠券已被删除时不重复处理。
func restoreCouponUsageInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if order.CouponID == nil || *order.CouponID == 0 {
		return nil
	}
	usageRepo := tx.CouponUsages()
	usages, err := usageRepo.ListByOrderID(order.ID)
	if err != nil {
		return err
	}
	if len(usages) > 0 {
		return nil
	}
	couponRepo := tx.Coupons()
	coupon, err := couponRepo.GetByIDForUpdate(*order.CouponID)
	if err != nil {
		return err
	}
	if coupon == nil {
		return nil
	}
	if err := usageRepo.Create(&coupondomain.CouponUsage{
		CouponID:       coupon.ID,
		UserID:         order.UserID,
		OrderID:        order.ID,
		DiscountAmount: order.DiscountAmount,
		CreatedAt:      now,
	}); err != nil {
		return err
	}
	return couponRepo.IncrementUsedCount(coupon.ID, 1)
}
