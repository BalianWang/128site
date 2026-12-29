package testchannel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/stretchr/testify/require"
)

var fixedNow = time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)

func readyConfig() config.GptRechargeConfig {
	return config.GptRechargeConfig{
		TestSKUCode:                 contract.TestSKUCode,
		TestSKUAllowedAccountIDs:    []string{"1001", " 1002 "},
		TestSKUDailyOrderLimit:      3,
		MockMerchantEnabled:         true,
		MockMerchantBaseURL:         "https://mock.example.test",
		MockMerchantAPIKey:          "mock-key",
		MockMerchantContractVersion: "v1",
	}
}

type fakeVerifier struct {
	identity contract.AccountIdentity
	err      error
	calls    int
	tenant   string
	digest   string
	ref      string
}

func (f *fakeVerifier) VerifySessionRechargeable(ctx context.Context, tenantID, browserDigest, sessionRef string) (contract.AccountIdentity, error) {
	f.calls++
	f.tenant = tenantID
	f.digest = browserDigest
	f.ref = sessionRef
	return f.identity, f.err
}

type fakeCounter struct {
	count    int64
	err      error
	calls    int
	gotSKU   string
	gotSince time.Time
}

func (f *fakeCounter) CountOrdersBySKUSince(skuCode string, since time.Time) (int64, error) {
	f.calls++
	f.gotSKU = skuCode
	f.gotSince = since
	return f.count, f.err
}

type alertEvent struct {
	kind      string
	taskID    uint
	attemptNo int
	detail    string
}

type fakeAlerts struct {
	events []alertEvent
}

func (f *fakeAlerts) AlertRecharge(kind string, taskID uint, attemptNo int, detail string) {
	f.events = append(f.events, alertEvent{kind: kind, taskID: taskID, attemptNo: attemptNo, detail: detail})
}

func newReadyService(t *testing.T, opts func(*Options)) (*Service, *fakeVerifier, *fakeCounter, *fakeAlerts) {
	t.Helper()
	verifier := &fakeVerifier{identity: contract.AccountIdentity{AccountID: "1001", Email: "user@example.test"}}
	counter := &fakeCounter{count: 1}
	alerts := &fakeAlerts{}
	options := Options{
		Config:          readyConfig(),
		MockClientReady: true,
		Verifier:        verifier,
		Counter:         counter,
		Alerts:          alerts,
		Now:             func() time.Time { return fixedNow },
	}
	if opts != nil {
		opts(&options)
	}
	// 测试可通过 Options 替换依赖，返回最终注入的实例而不是默认值。
	if injected, ok := options.Verifier.(*fakeVerifier); ok {
		verifier = injected
	}
	if injected, ok := options.Counter.(*fakeCounter); ok {
		counter = injected
	}
	return New(options), verifier, counter, alerts
}

func TestNewDisabledFailsClosed(t *testing.T) {
	s := NewDisabled()
	require.False(t, s.Ready())

	// 纯元数据判断不依赖就绪状态：内部测试 SKU 仍可被识别。
	require.True(t, s.IsTestSKU("MOCK001"))
	require.Equal(t, contract.ChannelMock, s.RouteForPlan(contract.TestPlanCode))

	_, err := s.VerifyAccount(context.Background(), "t", "d", "r")
	require.ErrorIs(t, err, contract.ErrTestChannelUnavailable)
	require.ErrorIs(t, s.AllowCreate(contract.AccountIdentity{AccountID: "1001"}), contract.ErrTestChannelUnavailable)
	require.ErrorIs(t, s.AuthorizeCreate(contract.AccountIdentity{AccountID: "1001"}), contract.ErrTestChannelUnavailable)
	require.ErrorIs(t, s.AuthorizeMockCreate("1001"), contract.ErrTestChannelUnavailable)

	// 未就绪时 mock001 目录不可用，真实套餐目录也不被标记为 only-test。
	include, only := s.CatalogFor(contract.TestPlanCode)
	require.False(t, include)
	require.False(t, only)
}

func TestReadyDelegatesConfigAndMockClient(t *testing.T) {
	s, _, _, _ := newReadyService(t, nil)
	require.True(t, s.Ready())

	disabled, _, _, _ := newReadyService(t, func(o *Options) {
		o.Config.MockMerchantEnabled = false
	})
	require.False(t, disabled.Ready())

	clientNotReady, _, _, _ := newReadyService(t, func(o *Options) {
		o.MockClientReady = false
	})
	require.False(t, clientNotReady.Ready())
}

func TestIsTestSKUNormalization(t *testing.T) {
	s, _, _, _ := newReadyService(t, nil)
	for _, raw := range []string{"MOCK001", " mock001 ", "Mock001"} {
		require.True(t, s.IsTestSKU(raw), raw)
	}
	for _, raw := range []string{"PLUS", "PRO50", "FOO", "", "MOCK"} {
		require.False(t, s.IsTestSKU(raw), raw)
	}
}

func TestCatalogForTruthTable(t *testing.T) {
	ready, _, _, _ := newReadyService(t, nil)
	disabled := NewDisabled()

	cases := []struct {
		name     string
		service  *Service
		query    string
		include  bool
		onlyTest bool
	}{
		{"empty", ready, "", false, false},
		{"whitespace", ready, "   ", false, false},
		{"unknown_plan", ready, "nope", false, false},
		{"real_plan_plus", ready, "plus", false, false},
		{"real_plan_normalized", ready, " PRO20 ", false, false},
		{"test_plan_ready", ready, "mock001", false, true},
		{"test_plan_case_space_ready", ready, " MOCK001 ", false, true},
		{"test_plan_disabled", disabled, "mock001", false, false},
		{"real_plan_disabled", disabled, "plus", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			include, only := tc.service.CatalogFor(tc.query)
			require.Equal(t, tc.include, include)
			require.Equal(t, tc.onlyTest, only)
		})
	}
}

func TestRouteForPlan(t *testing.T) {
	s, _, _, _ := newReadyService(t, nil)
	cases := map[string]contract.Channel{
		"plus":    contract.ChannelReal,
		"PRO5":    contract.ChannelReal,
		" pro20 ": contract.ChannelReal,
		"pro50":   contract.ChannelReal,
		"mock001": contract.ChannelMock,
		"MOCK001": contract.ChannelMock,
		"":        contract.ChannelUnknown,
		"unknown": contract.ChannelUnknown,
	}
	for plan, want := range cases {
		require.Equal(t, want, s.RouteForPlan(plan), plan)
	}
}

func TestVerifyAccount(t *testing.T) {
	t.Run("success_delegates_and_passes_arguments", func(t *testing.T) {
		s, verifier, _, _ := newReadyService(t, nil)
		id, err := s.VerifyAccount(context.Background(), "tenant-1", "digest-1", "ref-1")
		require.NoError(t, err)
		require.Equal(t, "1001", id.AccountID)
		require.Equal(t, 1, verifier.calls)
		require.Equal(t, "tenant-1", verifier.tenant)
		require.Equal(t, "digest-1", verifier.digest)
		require.Equal(t, "ref-1", verifier.ref)
	})

	t.Run("not_ready_does_not_call_verifier", func(t *testing.T) {
		s, verifier, _, _ := newReadyService(t, func(o *Options) {
			o.MockClientReady = false
		})
		id, err := s.VerifyAccount(context.Background(), "t", "d", "r")
		require.ErrorIs(t, err, contract.ErrTestChannelUnavailable)
		require.Equal(t, contract.AccountIdentity{}, id)
		require.Zero(t, verifier.calls)
	})

	t.Run("nil_verifier_fails_closed", func(t *testing.T) {
		s, _, _, alerts := newReadyService(t, func(o *Options) {
			o.Verifier = nil
		})
		_, err := s.VerifyAccount(context.Background(), "t", "d", "r")
		require.ErrorIs(t, err, contract.ErrTestChannelUnavailable)
		require.Len(t, alerts.events, 1)
		require.Equal(t, AlertKindVerifyUnavailable, alerts.events[0].kind)
		require.Equal(t, contract.ReasonVerifierUnavailable, alerts.events[0].detail)
	})

	t.Run("verifier_error_is_redacted_but_classifiable", func(t *testing.T) {
		upstream := errors.New("upstream free text token=secret email=user@example.test")
		s, _, _, alerts := newReadyService(t, func(o *Options) {
			o.Verifier = &fakeVerifier{err: upstream}
		})
		id, err := s.VerifyAccount(context.Background(), "t", "d", "r")
		require.ErrorIs(t, err, contract.ErrTestAccountVerifyFailed)
		// 原始上游错误不得进入 Error() 或错误链（cause 有意不保留），
		// 防止 Task 7/9 的通用 err 日志带出会话/账号派生文本。
		require.NotErrorIs(t, err, upstream)
		require.NotContains(t, err.Error(), "upstream free text")
		require.NotContains(t, err.Error(), "token=")
		require.NotContains(t, err.Error(), "user@example.test")
		require.Contains(t, err.Error(), contract.ErrTestAccountVerifyFailed.Error())
		require.Contains(t, err.Error(), contract.ReasonVerifyFailed)
		require.Equal(t, contract.AccountIdentity{}, id)
		require.Len(t, alerts.events, 1)
		require.Equal(t, AlertKindVerifyFailed, alerts.events[0].kind)
		require.Equal(t, contract.ReasonVerifyFailed, alerts.events[0].detail)
	})
}

func TestAllowCreateWhitelistAndQuota(t *testing.T) {
	t.Run("allowed_within_limit_uses_utc8_day_start", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, nil)
		err := s.AllowCreate(contract.AccountIdentity{AccountID: " 1002 "})
		require.NoError(t, err)
		require.Equal(t, 1, counter.calls)
		require.Equal(t, contract.TestSKUCode, counter.gotSKU)
		// 固定时刻 2026-12-29 16:00 UTC 正是 UTC+8 12-30 的日界，
		// 计数窗口起点应为 2026-12-29 16:00 UTC。
		require.Equal(t, fixedNow, counter.gotSince)
	})

	t.Run("denied_account_does_not_count", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, nil)
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "9999"})
		require.ErrorIs(t, err, contract.ErrTestAccountNotAllowed)
		require.Zero(t, counter.calls)
	})

	t.Run("empty_identity_denied", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, nil)
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "  "})
		require.ErrorIs(t, err, contract.ErrTestAccountNotAllowed)
		require.Zero(t, counter.calls)
	})

	t.Run("daily_limit_reached", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, func(o *Options) {
			o.Counter = &fakeCounter{count: 3}
		})
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestDailyLimitExceeded)
		require.Equal(t, 1, counter.calls)
	})

	t.Run("limit_zero_fails_closed_even_when_count_is_zero", func(t *testing.T) {
		for _, limit := range []int{0, -1} {
			s, _, counter, _ := newReadyService(t, func(o *Options) {
				o.Config.TestSKUDailyOrderLimit = limit
				o.Counter = &fakeCounter{count: 0}
			})
			err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
			require.ErrorIs(t, err, contract.ErrTestDailyLimitExceeded, "limit=%d", limit)
			require.Equal(t, 1, counter.calls)
		}
	})

	t.Run("counter_error_fails_closed_and_alerts", func(t *testing.T) {
		countErr := errors.New("count query failed: table orders token=secret")
		s, _, _, alerts := newReadyService(t, func(o *Options) {
			o.Counter = &fakeCounter{err: countErr}
		})
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestOrderCountUnavailable)
		// 计数存储原始错误同样不得经 Error()/错误链外溢。
		require.NotErrorIs(t, err, countErr)
		require.NotContains(t, err.Error(), "count query failed")
		require.NotContains(t, err.Error(), "token=")
		require.Contains(t, err.Error(), contract.ReasonCountUnavailable)
		require.Len(t, alerts.events, 1)
		require.Equal(t, AlertKindCountUnavailable, alerts.events[0].kind)
	})

	t.Run("nil_counter_fails_closed", func(t *testing.T) {
		s, _, _, alerts := newReadyService(t, func(o *Options) {
			o.Counter = nil
		})
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestOrderCountUnavailable)
		require.Len(t, alerts.events, 1)
	})

	t.Run("nil_alert_sink_is_safe_on_dependency_failure", func(t *testing.T) {
		s, _, _, _ := newReadyService(t, func(o *Options) {
			o.Alerts = nil
			o.Counter = &fakeCounter{err: errors.New("boom")}
		})
		// 未注入告警出口时，计数失败仍必须 fail-closed 返回错误，且不得 panic。
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestOrderCountUnavailable)
	})

	t.Run("not_ready_denied_before_counter", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, func(o *Options) {
			o.MockClientReady = false
		})
		err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestChannelUnavailable)
		require.Zero(t, counter.calls)
	})

	t.Run("day_boundary_uses_previous_cst_calendar_day", func(t *testing.T) {
		// 2026-12-29 15:59:59 UTC = 2026-12-29 23:59:59 CST，
		// 当日起点为 2026-12-28 16:00 UTC。
		justBeforeMidnight := time.Date(2026, 12, 29, 15, 59, 59, 0, time.UTC)
		counter := &fakeCounter{count: 0}
		s := New(Options{
			Config:          readyConfig(),
			MockClientReady: true,
			Counter:         counter,
			Now:             func() time.Time { return justBeforeMidnight },
		})
		require.NoError(t, s.AllowCreate(contract.AccountIdentity{AccountID: "1001"}))
		wantSince := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
		require.Equal(t, wantSince, counter.gotSince)
	})
}

func TestAuthorizeCreateInTransactionIsMemoryOnly(t *testing.T) {
	t.Run("allowed_without_counter", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, nil)
		require.NoError(t, s.AuthorizeCreate(contract.AccountIdentity{AccountID: "1001"}))
		require.Zero(t, counter.calls, "事务内授权不得查询配额计数")
	})

	t.Run("not_allowed", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, nil)
		err := s.AuthorizeCreate(contract.AccountIdentity{AccountID: "blocked"})
		require.ErrorIs(t, err, contract.ErrTestAccountNotAllowed)
		require.Zero(t, counter.calls)
	})

	t.Run("not_ready", func(t *testing.T) {
		s, _, counter, _ := newReadyService(t, func(o *Options) {
			o.Config.MockMerchantEnabled = false
		})
		err := s.AuthorizeCreate(contract.AccountIdentity{AccountID: "1001"})
		require.ErrorIs(t, err, contract.ErrTestChannelUnavailable)
		require.Zero(t, counter.calls)
	})
}

func TestAuthorizeMockCreateDoesNotCheckQuota(t *testing.T) {
	// 即使日限额为 0、计数很高，Router 每次 Mock Create 前的账号授权也只做
	// Ready+白名单的纯内存检查；配额只在事务外的 AllowCreate 执行。
	counter := &fakeCounter{count: 99}
	s := New(Options{
		Config: func() config.GptRechargeConfig {
			c := readyConfig()
			c.TestSKUDailyOrderLimit = 0
			return c
		}(),
		MockClientReady: true,
		Counter:         counter,
		Now:             func() time.Time { return fixedNow },
	})

	require.NoError(t, s.AuthorizeMockCreate("1002"))
	require.Zero(t, counter.calls)

	err := s.AuthorizeMockCreate("")
	require.ErrorIs(t, err, contract.ErrTestAccountNotAllowed)
	require.Zero(t, counter.calls)

	disabled := NewDisabled()
	require.ErrorIs(t, disabled.AuthorizeMockCreate("1001"), contract.ErrTestChannelUnavailable)
}

// TestDenialReasonsAreControlledTokens 锁定拒绝原因都是不含邮箱/空白的受控令牌，
// 避免把身份信息或上游自由文本拼进日志字段。
func TestDenialReasonsAreControlledTokens(t *testing.T) {
	reasons := []string{
		contract.ReasonNotReady,
		contract.ReasonAccountNotAllowed,
		contract.ReasonDailyLimitExceeded,
		contract.ReasonCountUnavailable,
		contract.ReasonVerifyFailed,
		contract.ReasonVerifierUnavailable,
	}
	for _, reason := range reasons {
		require.NotContains(t, reason, "@")
		require.NotContains(t, reason, " ")
		require.NotEmpty(t, reason)
	}
}

func TestTestChannelErrorExposesReasonWithoutCause(t *testing.T) {
	s, _, _, _ := newReadyService(t, func(o *Options) {
		o.Counter = &fakeCounter{err: errors.New("count query failed: table orders token=secret")}
	})
	err := s.AllowCreate(contract.AccountIdentity{AccountID: "1001"})

	var reasoner interface{ Reason() string }
	require.True(t, errors.As(err, &reasoner))
	require.Equal(t, contract.ReasonCountUnavailable, reasoner.Reason())
	require.NotContains(t, err.Error(), "count query failed")
}
