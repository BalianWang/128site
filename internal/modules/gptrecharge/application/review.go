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

// RequestAccountChange 凭完整证据申请安全换号：先把 proof 与本地事实逐项交叉核对，
// CanChangeAccount 全部成立后，在事务内撤销旧挑战与授权、推进提交代次、作废旧代次，
// 状态回到 awaiting_auth。证据不全、代次不符、本地事实矛盾、任务冻结或存在在途尝试一律拒绝，
// 人工备注不能绕过证据校验。
func (s *SubmitService) RequestAccountChange(_ context.Context, taskID uint, proof gptcontract.AttemptProof) error {
	task, err := s.store.GetTaskByID(taskID)
	if err != nil {
		return ErrChangeAccountDenied
	}
	if task == nil {
		return ErrChangeAccountDenied
	}
	if task.ID != proof.TaskID || task.AttemptNo != proof.AttemptNo {
		return ErrChangeAccountDenied
	}
	if !gptcontract.CanChangeAccount(proof) {
		return ErrChangeAccountDenied
	}
	if task.FrozenReason != "" {
		return ErrChangeAccountDenied
	}

	// 本地事实复核：任一与证据矛盾即拒绝。
	// 未建单：本地不得已绑定上游 UUID。
	if task.UpstreamUUID != nil {
		return ErrChangeAccountDenied
	}
	// 授权已终止：本地授权引用密文必须已清空。
	if task.GrantRefCiphertext != "" {
		return ErrChangeAccountDenied
	}
	// 无在途：任务不得处于 submitting / processing / verification。
	if _, inFlight := inFlightStatuses[task.Status]; inFlight {
		return ErrChangeAccountDenied
	}
	// 未耗卡：预留内部卡仍归本单且未核销。
	if err := s.requireReservedCard(task.ChildOrderID); err != nil {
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

// requireReservedCard 复核预留内部卡仍归本单且未核销；端口缺失 / 无预留卡 / 已核销均拒绝。
func (s *SubmitService) requireReservedCard(childID uint) error {
	if s.cards == nil {
		return ErrChangeAccountDenied
	}
	card, err := s.cards.ReservedRechargeCard(childID)
	if err != nil {
		return ErrChangeAccountDenied
	}
	if card.CardID == 0 || card.CardKey == "" {
		return ErrChangeAccountDenied
	}
	return nil
}
