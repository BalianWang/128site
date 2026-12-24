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

// RequestAccountChange 凭本地事实复核申请安全换号：按父订单 ID 定位任务，四枚证据
// 布尔由服务端在锁内复核本地事实后生成（取不到即 false），前端不得自证清白；
// CanChangeAccount 全部成立后，在事务内撤销旧挑战与授权、推进提交代次、作废旧代次，
// 状态回到 awaiting_auth。证据不全、代次不符、本地事实矛盾、任务冻结或存在在途尝试一律拒绝，
// 人工备注不能绕过证据校验。
func (s *SubmitService) RequestAccountChange(_ context.Context, parentOrderID uint) error {
	task, err := s.store.GetTaskByParentOrderID(parentOrderID)
	if err != nil {
		return ErrChangeAccountDenied
	}
	if task == nil {
		return ErrChangeAccountDenied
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
