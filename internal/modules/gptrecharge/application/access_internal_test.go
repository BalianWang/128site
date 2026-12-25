package application

import (
	"reflect"
	"testing"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

func TestAllowedActionsByStatus(t *testing.T) {
	cases := []struct {
		status gptdomain.Status
		frozen bool
		want   []string
	}{
		// 待付款单也允许保存找回码（付款前可存码、付款后才可换绑浏览器）。
		{gptdomain.StatusPendingPayment, false, []string{"pay", "issue_recovery_code", "recheck"}},
		{gptdomain.StatusAwaitingAuth, false, []string{"issue_recovery_code", "preview_grant", "confirm_grant", "change_account", "recheck"}},
		{gptdomain.StatusQueued, false, []string{"recheck"}},
		{gptdomain.StatusSubmitting, false, []string{"recheck"}},
		{gptdomain.StatusProcessing, false, []string{"recheck"}},
		{gptdomain.StatusVerification, false, []string{"recheck"}},
		{gptdomain.StatusManualReview, false, []string{"recheck"}},
		{gptdomain.StatusRefundPending, false, []string{"recheck"}},
		{gptdomain.StatusSucceeded, false, []string{}},
		{gptdomain.StatusClosed, false, []string{}},
		// 冻结单：任何状态都不提供动作。
		{gptdomain.StatusAwaitingAuth, true, []string{}},
		{gptdomain.StatusPendingPayment, true, []string{}},
	}
	for _, tc := range cases {
		if got := allowedActions(tc.status, tc.frozen); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("allowedActions(%s, frozen=%v) = %v, want %v", tc.status, tc.frozen, got, tc.want)
		}
	}
}

func TestConstructorsRejectNilCoreDependencies(t *testing.T) {
	t.Run("NewService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewService(Options{})
	})
	t.Run("NewAuthorizeService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewAuthorizeService(AuthorizeOptions{Merchant: nil})
	})
	t.Run("NewAuthorizeService nil merchant", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewAuthorizeService(AuthorizeOptions{Store: nil, Merchant: nil})
	})
	t.Run("NewSubmitService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewSubmitService(SubmitOptions{})
	})
	t.Run("NewPollService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewPollService(PollOptions{})
	})
	t.Run("NewReconcileService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewReconcileService(ReconcileOptions{Coordinator: nil})
	})
	t.Run("NewReconcileService nil coordinator", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewReconcileService(ReconcileOptions{Coordinator: nil})
	})
}

func expectPanic(t *testing.T) {
	t.Helper()
	if r := recover(); r == nil {
		t.Fatal("expected panic on nil core dependency")
	}
}
