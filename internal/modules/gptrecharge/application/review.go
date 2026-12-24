package application

import (
	"context"
	"errors"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// ErrChangeAccountDenied 安全换号证据不全、代次不符或状态不允许。
var ErrChangeAccountDenied = errors.New("recharge account change denied")

// RequestAccountChange 凭完整证据申请安全换号：CanChangeAccount 全部证据成立后，
// 在事务内撤销旧挑战与授权、推进提交代次、作废旧代次，状态回到 awaiting_auth。
// 证据不全、代次不符、任务冻结或状态不允许一律拒绝，人工备注不能绕过证据校验。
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
	switch task.Status {
	case gptdomain.StatusQueued, gptdomain.StatusSubmitting, gptdomain.StatusAwaitingAuth:
	default:
		return ErrChangeAccountDenied
	}
	if task.FrozenReason != "" {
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
