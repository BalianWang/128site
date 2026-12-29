package routingmerchant

import (
	"context"
	"errors"
	"fmt"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/stretchr/testify/require"
)

// mockUUID 生成符合保留前缀 + 12 位小写 hex 的模拟订单号。
func mockUUID(seq int) string {
	return gptcontract.MockOrderUUIDPrefix + fmt.Sprintf("%012x", seq)
}

// realUUID 生成不会命中 Mock 保留前缀的真实订单号形态。
func realUUID(seq int) string {
	return fmt.Sprintf("11111111-1111-4111-8111-%012d", seq)
}

// fakeMerchant 是可记录调用参数与返回的商户端口替身。
type fakeMerchant struct {
	creates      []gptcontract.CreateInput
	queryBatches [][]string
	createErr    error
	queryErr     error
	queryFn      func(ids []string) ([]gptcontract.Result, error)
	authReady    bool
}

func (m *fakeMerchant) Create(_ context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	m.creates = append(m.creates, input)
	if m.createErr != nil {
		return gptcontract.Accepted{}, m.createErr
	}
	return gptcontract.Accepted{UpstreamUUID: "accepted-" + input.CardKey, CardKey: input.CardKey}, nil
}

func (m *fakeMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	m.queryBatches = append(m.queryBatches, append([]string(nil), ids...))
	if m.queryErr != nil {
		return nil, m.queryErr
	}
	if m.queryFn != nil {
		return m.queryFn(ids)
	}
	out := make([]gptcontract.Result, 0, len(ids))
	for _, id := range ids {
		out = append(out, gptcontract.Result{UpstreamUUID: id, Status: gptcontract.MerchantStatusSuccess})
	}
	return out, nil
}

func (m *fakeMerchant) AuthorizationContractReady() bool { return m.authReady }

// queryOnlyMerchant 只实现 Merchant，不实现 AuthCapability。
type queryOnlyMerchant struct {
	createErr error
	queryErr  error
}

func (m *queryOnlyMerchant) Create(context.Context, gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, m.createErr
}

func (m *queryOnlyMerchant) Query(context.Context, []string) ([]gptcontract.Result, error) {
	return nil, m.queryErr
}

// fakeTestChannel 只实现 Router 实际调用的授权方法；其余方法经嵌入接口兜底。
type fakeTestChannel struct {
	gptcontract.RechargeTestChannel
	authCalls      int
	authorizedAcct string
	authErr        error
	ready          bool
}

func (c *fakeTestChannel) AuthorizeMockCreate(accountID string) error {
	c.authCalls++
	c.authorizedAcct = accountID
	return c.authErr
}

func (c *fakeTestChannel) Ready() bool { return c.ready }

func newTestRouter(t *testing.T, real, mock gptcontract.Merchant, channel gptcontract.RechargeTestChannel) *Router {
	t.Helper()
	return New(real, mock, channel)
}

func mockCreateInput(accountID, cardKey string) gptcontract.CreateInput {
	return gptcontract.CreateInput{
		MerchantID:     "merchant-1",
		IdempotencyKey: "idem-1",
		CardKey:        cardKey,
		Email:          "buyer@example.com",
		AccountID:      accountID,
	}
}

func TestCreateMockAuthorizedAndRoutedToMockOnly(t *testing.T) {
	real := &fakeMerchant{}
	mock := &fakeMerchant{}
	channel := &fakeTestChannel{ready: true}
	router := newTestRouter(t, real, mock, channel)

	accepted, err := router.Create(context.Background(),
		mockCreateInput("acct-whitelisted", "MOCK001-CARD-SECRET"))
	require.NoError(t, err)
	require.Equal(t, "MOCK001-CARD-SECRET", accepted.CardKey)

	require.Len(t, mock.creates, 1)
	require.Zero(t, len(real.creates), "MOCK 卡不得触达真实商户")
	require.Equal(t, "acct-whitelisted", mock.creates[0].AccountID)
	require.Equal(t, "MOCK001-CARD-SECRET", mock.creates[0].CardKey)
	require.Equal(t, 1, channel.authCalls)
	require.Equal(t, "acct-whitelisted", channel.authorizedAcct)
}

func TestCreateMockAuthorizationFailureMakesNoHTTP(t *testing.T) {
	denied := func(t *testing.T, channel gptcontract.RechargeTestChannel, wantAuthErr error) {
		t.Helper()
		real := &fakeMerchant{}
		mock := &fakeMerchant{}
		router := newTestRouter(t, real, mock, channel)

		_, err := router.Create(context.Background(), mockCreateInput("acct-1", "MOCK001-CARD"))
		require.Error(t, err)
		require.ErrorIs(t, err, gptcontract.ErrMerchantRejected,
			"模拟商户授权失败必须映射为 ErrMerchantRejected")
		if wantAuthErr != nil {
			require.ErrorIs(t, err, wantAuthErr, "原始固定拒绝哨兵应保留在错误链")
		}
		require.Zero(t, len(mock.creates), "授权失败不得调用 mock HTTP")
		require.Zero(t, len(real.creates), "授权失败不得调用真实 HTTP")
	}

	t.Run("nil channel is disabled", func(t *testing.T) {
		denied(t, nil, gptcontract.ErrTestChannelUnavailable)
	})
	t.Run("not ready", func(t *testing.T) {
		denied(t, &fakeTestChannel{ready: false, authErr: gptcontract.ErrTestChannelUnavailable},
			gptcontract.ErrTestChannelUnavailable)
	})
	t.Run("account not whitelisted", func(t *testing.T) {
		denied(t, &fakeTestChannel{ready: true, authErr: gptcontract.ErrTestAccountNotAllowed},
			gptcontract.ErrTestAccountNotAllowed)
	})
	t.Run("empty account id", func(t *testing.T) {
		// 白名单实现把空账号判为不允许；Router 不自行放宽，错误仍为拒绝。
		denied(t, &fakeTestChannel{ready: true, authErr: gptcontract.ErrTestAccountNotAllowed},
			gptcontract.ErrTestAccountNotAllowed)
	})
}

func TestCreateRealPlansRoutedToRealOnly(t *testing.T) {
	prefixes := map[string]string{
		"PLUS-":  "plus",
		"PRO5-":  "pro5",
		"PRO20-": "pro20",
		"PRO50-": "pro50",
	}
	for prefix, plan := range prefixes {
		t.Run(plan, func(t *testing.T) {
			real := &fakeMerchant{}
			mock := &fakeMerchant{}
			channel := &fakeTestChannel{ready: true}
			router := newTestRouter(t, real, mock, channel)

			cardKey := prefix + "CARD-SECRET"
			_, err := router.Create(context.Background(), mockCreateInput("acct-1", cardKey))
			require.NoError(t, err)
			require.Len(t, real.creates, 1)
			require.Equal(t, cardKey, real.creates[0].CardKey)
			require.Zero(t, len(mock.creates), "真实四档不得触达 mock")
			require.Zero(t, channel.authCalls, "真实卡不走 mock 账号授权")
		})
	}
}

func TestCreateUnknownCardPrefixRejected(t *testing.T) {
	for _, cardKey := range []string{"", "UNKNOWN-CARD", "MOCK999-CARD", "mock001withoutdash"} {
		t.Run(fmt.Sprintf("%q", cardKey), func(t *testing.T) {
			real := &fakeMerchant{}
			mock := &fakeMerchant{}
			channel := &fakeTestChannel{ready: true}
			router := newTestRouter(t, real, mock, channel)

			_, err := router.Create(context.Background(), mockCreateInput("acct-1", cardKey))
			require.ErrorIs(t, err, gptcontract.ErrMerchantRejected)
			require.Zero(t, len(real.creates))
			require.Zero(t, len(mock.creates))
			require.Zero(t, channel.authCalls)
		})
	}
}

func TestCreateMockNilMockClientReturnsNotConfigured(t *testing.T) {
	real := &fakeMerchant{}
	channel := &fakeTestChannel{ready: true}
	router := New(real, nil, channel)

	_, err := router.Create(context.Background(), mockCreateInput("acct-1", "MOCK001-CARD"))
	require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
	require.Equal(t, 1, channel.authCalls, "授权应先于 mock 客户端缺失检查")
	require.Zero(t, len(real.creates))
}

func TestCreateRealNilClientReturnsNotConfiguredAndNoFallback(t *testing.T) {
	mock := &fakeMerchant{}
	channel := &fakeTestChannel{ready: true}
	router := New(nil, mock, channel)

	_, err := router.Create(context.Background(), mockCreateInput("acct-1", "PLUS-CARD"))
	require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
	require.Zero(t, len(mock.creates), "真实未配置时不得回落 mock")
}

func TestCreateMockUpstreamErrorPropagated(t *testing.T) {
	mock := &fakeMerchant{createErr: gptcontract.ErrMerchantProtocol}
	router := New(&fakeMerchant{}, mock, &fakeTestChannel{ready: true})

	_, err := router.Create(context.Background(), mockCreateInput("acct-1", "MOCK001-CARD"))
	require.ErrorIs(t, err, gptcontract.ErrMerchantProtocol)
}

func TestQueryPartitionsAndPreservesQueueOrderDuplicatesAndConflicts(t *testing.T) {
	r1 := realUUID(1)
	m1 := mockUUID(1)
	// 同 UUID 两条不一致结果：冲突证据必须全部保留。
	realResults := []gptcontract.Result{
		{UpstreamUUID: r1, Status: gptcontract.MerchantStatusSuccess},
		{UpstreamUUID: r1, Status: gptcontract.MerchantStatusFailed},
	}
	mockResults := []gptcontract.Result{
		{UpstreamUUID: m1, Status: gptcontract.MerchantStatusSuccess},
	}

	real := &fakeMerchant{queryFn: func(ids []string) ([]gptcontract.Result, error) {
		// 未知 ID 仍会发往真实通道（由上游跳过），只是不产生输出。
		require.Equal(t, []string{r1, r1, r1, realUUID(99)}, ids,
			"真实通道只收到真实 UUID，且重复请求逐项保留")
		return realResults, nil
	}}
	mock := &fakeMerchant{queryFn: func(ids []string) ([]gptcontract.Result, error) {
		require.Equal(t, []string{m1}, ids)
		return mockResults, nil
	}}
	router := New(real, mock, &fakeTestChannel{ready: true})

	// [real, mock, real, duplicate(real)]，另加空白项与未知项。
	ids := []string{r1, m1, r1, r1, "  ", realUUID(99)}
	results, err := router.Query(context.Background(), ids)
	require.NoError(t, err)

	// 三次 real 出现，每次携带两条冲突结果；mock 一条；空白/未知无结果。
	require.Len(t, results, 3*len(realResults)+len(mockResults))
	got := make([]string, 0, len(results))
	for _, r := range results {
		got = append(got, r.UpstreamUUID+":"+r.Status)
	}
	want := []string{
		r1 + ":" + gptcontract.MerchantStatusSuccess,
		r1 + ":" + gptcontract.MerchantStatusFailed,
		m1 + ":" + gptcontract.MerchantStatusSuccess,
		r1 + ":" + gptcontract.MerchantStatusSuccess,
		r1 + ":" + gptcontract.MerchantStatusFailed,
		r1 + ":" + gptcontract.MerchantStatusSuccess,
		r1 + ":" + gptcontract.MerchantStatusFailed,
	}
	require.Equal(t, want, got, "结果必须按输入 UUID 队列保序合并")
}

func TestQueryTrimsWhitespaceBeforePartitionAndLookup(t *testing.T) {
	id := realUUID(2)
	real := &fakeMerchant{queryFn: func(ids []string) ([]gptcontract.Result, error) {
		require.Equal(t, []string{id}, ids)
		return []gptcontract.Result{{UpstreamUUID: id, Status: gptcontract.MerchantStatusSuccess}}, nil
	}}
	router := New(real, &fakeMerchant{}, nil)

	results, err := router.Query(context.Background(), []string{"  " + id + "  "})
	require.NoError(t, err)
	require.Len(t, results, 1)
}

func TestQueryEmptyInputMakesNoCalls(t *testing.T) {
	real := &fakeMerchant{}
	mock := &fakeMerchant{}
	router := New(real, mock, &fakeTestChannel{})

	results, err := router.Query(context.Background(), nil)
	require.NoError(t, err)
	require.Empty(t, results)
	require.Empty(t, real.queryBatches)
	require.Empty(t, mock.queryBatches)

	results, err = router.Query(context.Background(), []string{"", "   "})
	require.NoError(t, err)
	require.Empty(t, results)
	require.Empty(t, real.queryBatches)
	require.Empty(t, mock.queryBatches)
}

func TestQueryChunksAt100PerChannel(t *testing.T) {
	t.Run("real 205", func(t *testing.T) {
		real := &fakeMerchant{}
		router := New(real, &fakeMerchant{}, nil)
		ids := make([]string, 205)
		for i := range ids {
			ids[i] = realUUID(i + 1)
		}

		_, err := router.Query(context.Background(), ids)
		require.NoError(t, err)
		require.Equal(t, [][]string{
			ids[0:100], ids[100:200], ids[200:205],
		}, real.queryBatches)
	})

	t.Run("mock 150", func(t *testing.T) {
		mock := &fakeMerchant{}
		router := New(&fakeMerchant{}, mock, &fakeTestChannel{ready: true})
		ids := make([]string, 150)
		for i := range ids {
			ids[i] = mockUUID(i + 1)
		}

		_, err := router.Query(context.Background(), ids)
		require.NoError(t, err)
		require.Equal(t, [][]string{ids[0:100], ids[100:150]}, mock.queryBatches)
	})

	t.Run("mixed 101 each keeps per-channel chunk sizes", func(t *testing.T) {
		real := &fakeMerchant{}
		mock := &fakeMerchant{}
		router := New(real, mock, &fakeTestChannel{ready: true})
		var ids []string
		for i := 0; i < 101; i++ {
			ids = append(ids, realUUID(i+1), mockUUID(i+1))
		}

		_, err := router.Query(context.Background(), ids)
		require.NoError(t, err)
		require.Len(t, real.queryBatches, 2)
		require.Len(t, mock.queryBatches, 2)
		require.Len(t, real.queryBatches[0], 100)
		require.Len(t, real.queryBatches[1], 1)
		require.Len(t, mock.queryBatches[0], 100)
		require.Len(t, mock.queryBatches[1], 1)

		// 每个通道收到的 UUID 并集与顺序对应原请求过滤结果。
		var wantReal, wantMock []string
		for _, id := range ids {
			if gptcontract.IsMockOrderUUID(id) {
				wantMock = append(wantMock, id)
			} else {
				wantReal = append(wantReal, id)
			}
		}
		require.Equal(t, wantReal, flattenBatches(real.queryBatches))
		require.Equal(t, wantMock, flattenBatches(mock.queryBatches))
	})
}

func flattenBatches(batches [][]string) []string {
	var out []string
	for _, b := range batches {
		out = append(out, b...)
	}
	return out
}

func TestQueryMockUnavailableErrorsBeforeCallingReal(t *testing.T) {
	real := &fakeMerchant{}
	mockID := mockUUID(1)
	realID := realUUID(1)

	t.Run("nil mock", func(t *testing.T) {
		router := New(real, nil, &fakeTestChannel{ready: true})
		_, err := router.Query(context.Background(), []string{realID, mockID})
		require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
		require.Empty(t, real.queryBatches, "mock 不可用时不得提前调用真实通道，避免部分成功")
	})

	t.Run("nil channel disables mock even when client passed", func(t *testing.T) {
		mock := &fakeMerchant{}
		router := New(real, mock, nil)
		_, err := router.Query(context.Background(), []string{mockID})
		require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
		require.Empty(t, mock.queryBatches)
		require.Empty(t, real.queryBatches)
	})

	t.Run("malformed prefix-bearing id fails closed without real call", func(t *testing.T) {
		// 12 位大写 hex 属于非规范后缀：路由识别只看保留前缀，因此仍归 mock。
		// mock 未配置时必须整体报错，绝不能把该 ID 发到真实上游。
		malformed := gptcontract.MockOrderUUIDPrefix + "ABCDEF012345"
		real := &fakeMerchant{}
		mock := &fakeMerchant{}
		router := New(real, nil, &fakeTestChannel{ready: true})

		_, err := router.Query(context.Background(), []string{realID, malformed})
		require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
		require.Empty(t, real.queryBatches, "带 mock 前缀的异常 ID 不得落入真实通道")
		require.Empty(t, mock.queryBatches)
	})

	t.Run("malformed prefix-bearing id routes to mock when available", func(t *testing.T) {
		malformed := gptcontract.MockOrderUUIDPrefix + "ABCDEF012345"
		real := &fakeMerchant{}
		mock := &fakeMerchant{}
		router := New(real, mock, &fakeTestChannel{ready: true})

		results, err := router.Query(context.Background(), []string{malformed})
		require.NoError(t, err)
		require.Len(t, mock.queryBatches, 1)
		require.Equal(t, []string{malformed}, flattenBatches(mock.queryBatches))
		require.Empty(t, real.queryBatches)
		require.Equal(t, malformed, results[0].UpstreamUUID)
	})
}

func TestQueryRealUnavailableErrorsBeforeCallingReal(t *testing.T) {
	mock := &fakeMerchant{}
	router := New(nil, mock, &fakeTestChannel{ready: true})

	_, err := router.Query(context.Background(), []string{realUUID(1)})
	require.ErrorIs(t, err, gptcontract.ErrMerchantNotConfigured)
	require.Empty(t, mock.queryBatches, "真实未配置时不得用 mock 兜底真实查询")
}

func TestQuerySubcallFailureFailsWholeCallWithoutRetryOrFallback(t *testing.T) {
	t.Run("mock failure after real success discards partial results", func(t *testing.T) {
		real := &fakeMerchant{}
		mock := &fakeMerchant{queryErr: gptcontract.ErrMerchantProtocol}
		router := New(real, mock, &fakeTestChannel{ready: true})

		results, err := router.Query(context.Background(), []string{realUUID(1), mockUUID(1)})
		require.ErrorIs(t, err, gptcontract.ErrMerchantProtocol)
		require.Nil(t, results, "子调用失败必须整体返回错误，不返回部分合并结果")
		require.Len(t, real.queryBatches, 1, "不得重试")
		require.Len(t, mock.queryBatches, 1)
	})

	t.Run("real failure does not fall back to mock", func(t *testing.T) {
		real := &fakeMerchant{queryErr: errors.New("transport failure")}
		mock := &fakeMerchant{}
		router := New(real, mock, &fakeTestChannel{ready: true})

		_, err := router.Query(context.Background(), []string{realUUID(1), mockUUID(1)})
		require.Error(t, err)
		require.Len(t, real.queryBatches, 1)
		// mock 排在 real 之后：real 失败即整体失败，mock 不再被调用（无回落）。
		require.Empty(t, mock.queryBatches)
	})
}

func TestQueryIgnoresBlankUpstreamUUIDRows(t *testing.T) {
	id := realUUID(3)
	real := &fakeMerchant{queryFn: func([]string) ([]gptcontract.Result, error) {
		return []gptcontract.Result{
			{UpstreamUUID: "", Status: gptcontract.MerchantStatusSuccess},
			{UpstreamUUID: id, Status: gptcontract.MerchantStatusFailed},
		}, nil
	}}
	router := New(real, &fakeMerchant{}, nil)

	results, err := router.Query(context.Background(), []string{id})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, id, results[0].UpstreamUUID)
}

func TestAuthorizationContractReadyFollowsOnlyReal(t *testing.T) {
	t.Run("nil real is not ready", func(t *testing.T) {
		router := New(nil, &fakeMerchant{authReady: true}, &fakeTestChannel{})
		require.False(t, router.AuthorizationContractReady())
	})

	t.Run("real ready", func(t *testing.T) {
		router := New(&fakeMerchant{authReady: true}, &fakeMerchant{authReady: false}, nil)
		require.True(t, router.AuthorizationContractReady())
	})

	t.Run("real not ready", func(t *testing.T) {
		router := New(&fakeMerchant{authReady: false}, &fakeMerchant{authReady: true}, nil)
		require.False(t, router.AuthorizationContractReady(),
			"mock 契约就绪不得放行真实销售闸门")
	})

	t.Run("real without auth capability", func(t *testing.T) {
		router := New(&queryOnlyMerchant{}, &fakeMerchant{authReady: true}, nil)
		require.False(t, router.AuthorizationContractReady())
	})
}
