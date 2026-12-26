package application

import (
	"context"
	"errors"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// ErrChangeAccountDenied 安全换号证据不全、代次不符、本地事实与证据矛盾或状态不允许。
var ErrChangeAccountDenied = errors.New("recharge account change denied")

// inFlightStatuses 存在在途 / 未决上游尝试的状态；这些状态下本地不能放行换号。
var inFlightStatuses = map[gptdomain.Status]struct{}{
	gptdomain.StatusSubmitting:   {},
	gptdomain.StatusProcessing:   {},
	gptdomain.StatusVerification: {},
}

// RequestAccountChange 凭本地事实复核申请安全换号：按父订单 ID 定位任务，先做
// 归属双校验（租户 + 浏览器摘要 + 访问版本），再由服务端在锁内复核本地事实生成四枚
// 证据布尔（取不到即 false），前端不得自证清白；CanChangeAccount 全部成立后，在
// 事务内撤销旧挑战与授权、推进提交代次、作废旧代次，状态回到 awaiting_auth。证据不全、
// 代次不符、本地事实矛盾、任务冻结或存在在途尝试一律拒绝，人工备注不能绕过证据校验。
// 归属校验未通过时零副作用：不清挑战、不清授权引用、不推进 attempt、不改卡。
func (s *SubmitService) RequestAccountChange(_ context.Context, parentOrderID uint, actor gptcontract.Actor) error {
	task, err := s.loadOwnedTask(parentOrderID, actor)
	if err != nil {
		return err
	}
	if task.FrozenReason != "" {
		return ErrChangeAccountDenied
	}

	// 本地事实复核：四布尔全部由本地事实推导，事实不可靠时该条件判 false。
	// 未建单：本地不得已绑定上游 UUID。
	noOrderCreated := task.UpstreamUUID == nil
	// 授权已终止：本地授权引用密文必须已清空。
	grantTerminated := task.GrantRefCiphertext == ""
	// 无在途：任务不得处于 submitting / processing / verification。
	_, inFlight := inFlightStatuses[task.Status]
	noPendingAttempt := !inFlight
	// 未耗卡：预留内部卡仍归本单且未核销。
	cardNotConsumed := s.cardStillReserved(task.ChildOrderID)

	proof := gptcontract.AttemptProof{
		EvidenceSource:   gptcontract.EvidenceLocalRecord,
		TaskID:           task.ID,
		AttemptNo:        task.AttemptNo,
		NoOrderCreated:   noOrderCreated,
		CardNotConsumed:  cardNotConsumed,
		GrantTerminated:  grantTerminated,
		NoPendingAttempt: noPendingAttempt,
	}
	if !gptcontract.CanChangeAccount(proof) {
		return ErrChangeAccountDenied
	}

	switch task.Status {
	case gptdomain.StatusQueued, gptdomain.StatusAwaitingAuth:
	default:
		return ErrChangeAccountDenied
	}

	advanced, err := s.store.RevokeAndAdvanceAttempt(task.ID, task.Version, s.now())
	if err != nil {
		return ErrChangeAccountDenied
	}
	if !advanced {
		return ErrChangeAccountDenied
	}
	return nil
}

// loadOwnedTask 复核访问主体是否持有该父单任务：只比站点与浏览器摘要（缺陷 35：
// 访问版本是单笔任务的内部 CAS 状态，不参与鉴权），与 AuthorizeService 的归属口径相同。
// 只读操作，不产生任何副作用；任一不匹配、主体为空或任务不存在一律返回 ErrAccessDenied。
func (s *SubmitService) loadOwnedTask(parentOrderID uint, actor gptcontract.Actor) (*gptdomain.Task, error) {
	if parentOrderID == 0 || actor.BrowserDigest == "" || actor.TenantID == "" {
		return nil, ErrAccessDenied
	}
	task, err := s.store.GetTaskByParentOrderID(parentOrderID)
	if err != nil || task == nil {
		return nil, ErrAccessDenied
	}
	// 身份只认站点 + 浏览器摘要；版本以单笔任务为准，不参与鉴权（缺陷 35）。
	if task.TenantID != actor.TenantID ||
		task.BrowserDigest != actor.BrowserDigest {
		return nil, ErrAccessDenied
	}
	return task, nil
}

// cardStillReserved 复核预留内部卡仍归本单且未核销；端口缺失 / 无预留卡 / 已核销均按 false 处理。
func (s *SubmitService) cardStillReserved(childID uint) bool {
	if s.cards == nil {
		return false
	}
	card, err := s.cards.ReservedRechargeCard(childID)
	if err != nil {
		return false
	}
	return card.CardID != 0 && card.CardKey != ""
}
