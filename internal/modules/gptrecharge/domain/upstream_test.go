package domain

import "testing"

func TestClassifyUpstreamFailureTable(t *testing.T) {
	cases := []struct {
		status int
		code   int
		class  FailureClass
		disp   Disposition
		card   CardRule
	}{
		{400, 40005, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40008, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40024, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40027, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40020, FailureBusinessRejected, DisposeManualReview, CardHold},
		{400, 40009, FailureBusinessRejected, DisposeManualReview, CardHold},
		{400, 40022, FailureUpstream, DisposeManualReview, CardHold},
		{400, 40012, FailureUpstream, DisposeManualReview, CardHold},
		{409, 40902, FailureCardUnusable, DisposeManualReview, CardIsolate},
		{409, 40903, FailureCardUnusable, DisposeManualReview, CardIsolate},
		// 40904 同键不同请求：原请求是否受理不明，归未决，不进协议明确拒绝类。
		{409, 40904, FailureUnknown, DisposeManualReview, CardHold},
		// 42200 参数不合法：明确参数拒绝，仍走协议类。
		{422, 42200, FailureProtocol, DisposeManualReview, CardHold},
		// 5xx 优先级高于正文业务码：5xx 携带业务拒绝码仍按未决冻结。
		{503, 40020, FailureUnknown, DisposeManualReview, CardHold},
		{500, 42200, FailureUnknown, DisposeManualReview, CardHold},
		{429, 42902, FailureUnknown, DisposeManualReview, CardHold}, // 未知→冻结人工（T13）
		{503, 50300, FailureUnknown, DisposeManualReview, CardHold},
		{500, 50001, FailureUnknown, DisposeManualReview, CardHold},
		{0, 40904, FailureUnknown, DisposeManualReview, CardHold}, // 无响应/无码 → 未决
		{0, 0, FailureUnknown, DisposeManualReview, CardHold},         // 超时/无响应
	}
	for _, c := range cases {
		class := ClassifyUpstreamFailure(c.status, c.code)
		if class != c.class {
			t.Errorf("status=%d code=%d: class=%q, want %q", c.status, c.code, class, c.class)
		}
		if disp := class.Disposition(); disp != c.disp {
			t.Errorf("status=%d code=%d: disposition=%q, want %q", c.status, c.code, disp, c.disp)
		}
		if card := class.CardRule(); card != c.card {
			t.Errorf("status=%d code=%d: card=%q, want %q", c.status, c.code, card, c.card)
		}
	}
}

func TestClassifySessionExpiredFamily(t *testing.T) {
	for _, code := range []int{40006, 40007, 40025, 40026} {
		if got := ClassifyUpstreamFailure(400, code); got != FailureSessionExpired {
			t.Errorf("code=%d class=%q, want session_expired", code, got)
		}
	}
}

func TestDispositionOnlyTwoValues(t *testing.T) {
	for _, class := range []FailureClass{
		FailureSessionExpired, FailureBusinessRejected, FailureCardUnusable,
		FailureProtocol, FailureThrottled, FailureUpstream, FailureUnknown,
	} {
		switch disp := class.Disposition(); disp {
		case DisposeManualReview, DisposeRetryAfterAuth:
		default:
			t.Errorf("class %q has unknown disposition %q", class, disp)
		}
	}
}

func TestCardRuleOnlyTwoValues(t *testing.T) {
	for _, class := range []FailureClass{
		FailureSessionExpired, FailureBusinessRejected, FailureCardUnusable,
		FailureProtocol, FailureThrottled, FailureUpstream, FailureUnknown,
	} {
		switch card := class.CardRule(); card {
		case CardHold, CardIsolate:
		default:
			t.Errorf("class %q has unknown card rule %q", class, card)
		}
	}
}
