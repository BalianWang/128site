package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dujiao-next/internal/constants"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	. "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

type fakeTestChannel struct {
	gptcontract.RechargeTestChannel

	ready        bool
	isTestSKU    bool
	identity     gptcontract.AccountIdentity
	verifyErr    error
	allowErr     error
	authorizeErr error

	verifyCalls    int
	allowCalls     int
	authorizeCalls int
}

func (c *fakeTestChannel) Ready() bool { return c.ready }

func (c *fakeTestChannel) IsTestSKU(raw string) bool {
	return c.isTestSKU || gptcontract.IsInternalTestSKU(raw)
}

func (c *fakeTestChannel) VerifyAccount(_ context.Context, _, _, _ string) (gptcontract.AccountIdentity, error) {
	c.verifyCalls++
	if c.verifyErr != nil {
		return gptcontract.AccountIdentity{}, c.verifyErr
	}
	return c.identity, nil
}

func (c *fakeTestChannel) AllowCreate(gptcontract.AccountIdentity) error {
	c.allowCalls++
	return c.allowErr
}

func (c *fakeTestChannel) AuthorizeCreate(gptcontract.AccountIdentity) error {
	c.authorizeCalls++
	return c.authorizeErr
}

type recordingAccountGate struct {
	calls int
	err   error
}

func (g *recordingAccountGate) EnsureSessionRechargeable(context.Context, string, string, string) error {
	g.calls++
	return g.err
}

type countingTaskLookup struct {
	inner gptcontract.RechargeTaskLookup
	calls int
	err   error
}

func (l *countingTaskLookup) GetTaskByRequestKey(tenantID, requestKey string) (*gptdomain.Task, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	return l.inner.GetTaskByRequestKey(tenantID, requestKey)
}

func (f rechargeFixture) addMockSKU(t *testing.T) uint {
	t.Helper()
	sku := newSKU(f.product.ID, gptcontract.TestSKUCode)
	if err := f.db.Create(&sku).Error; err != nil {
		t.Fatalf("create mock sku failed: %v", err)
	}
	f.skus[gptcontract.TestSKUCode] = sku
	return sku.ID
}

func newSKU(productID uint, code string) productdomain.ProductSKU {
	return productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          code,
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		CostPriceAmount:  money.FromDecimal(decimal.NewFromInt(50)),
		IsActive:         true,
		ManualStockTotal: constants.ManualStockUnlimited,
	}
}

func TestMockOrderPrecheckHitReplaysEvenWhenChannelUnavailable(t *testing.T) {
	conditions := []struct {
		name         string
		ready        bool
		verifyErr    error
		allowErr     error
		authorizeErr error
	}{
		{name: "closed", ready: false, verifyErr: gptcontract.ErrTestChannelUnavailable},
		{name: "empty_whitelist", ready: true, allowErr: gptcontract.ErrTestAccountNotAllowed},
		{name: "probe_unavailable", ready: true, verifyErr: gptcontract.ErrTestAccountVerifyFailed},
		{name: "quota_exceeded", ready: true, allowErr: gptcontract.ErrTestDailyLimitExceeded},
	}

	for _, tc := range conditions {
		t.Run(tc.name, func(t *testing.T) {
			f, channel, lookup := newMockOrderFixture(t)
			f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-replay-"+tc.name)

			first, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-replay-key", "buyer@example.test"))
			if err != nil {
				t.Fatalf("initial mock checkout failed: %v", err)
			}
			if first == nil || first.ID == 0 {
				t.Fatalf("initial order is empty: %+v", first)
			}

			channel.ready = tc.ready
			channel.verifyErr = tc.verifyErr
			channel.allowErr = tc.allowErr
			channel.authorizeErr = tc.authorizeErr
			beforeOrders := f.countOrders(t)
			beforeTasks := f.countTasks(t)

			replayed, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-replay-key", "buyer@example.test"))
			if err != nil {
				t.Fatalf("idempotent replay must succeed despite closed/failed channel, got %v", err)
			}
			if replayed.ID != first.ID {
				t.Fatalf("replay order ID = %d, want %d", replayed.ID, first.ID)
			}
			if f.countOrders(t) != beforeOrders || f.countTasks(t) != beforeTasks {
				t.Fatalf("replay created records: orders %d->%d tasks %d->%d",
					beforeOrders, f.countOrders(t), beforeTasks, f.countTasks(t))
			}
			if channel.verifyCalls != 1 || channel.allowCalls != 1 || channel.authorizeCalls != 1 {
				t.Fatalf("precheck-hit retry must skip external checks: verify=%d allow=%d authorize=%d",
					channel.verifyCalls, channel.allowCalls, channel.authorizeCalls)
			}
			if lookup.calls != 2 {
				t.Fatalf("external idempotency lookup calls = %d, want initial + replay", lookup.calls)
			}
		})
	}
}

func TestNewMockOrderRejectionsDoNotCreateCancelOrClaim(t *testing.T) {
	cases := []struct {
		name      string
		ready     bool
		verifyErr error
		allowErr  error
	}{
		{name: "not_ready", ready: false, verifyErr: gptcontract.ErrTestChannelUnavailable},
		{name: "probe_failed", ready: true, verifyErr: gptcontract.ErrTestAccountVerifyFailed},
		{name: "not_whitelisted", ready: true, allowErr: gptcontract.ErrTestAccountNotAllowed},
		{name: "daily_limit", ready: true, allowErr: gptcontract.ErrTestDailyLimitExceeded},
		{name: "count_unavailable", ready: true, allowErr: gptcontract.ErrTestOrderCountUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, channel, _ := newMockOrderFixture(t)
			old := seedOldPendingOrder(t, f)
			f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-reject-"+tc.name)

			channel.ready = tc.ready
			channel.verifyErr = tc.verifyErr
			channel.allowErr = tc.allowErr

			_, err := f.svc.CreateRechargeOrder(mockInputForSecondSession(f, "mock-reject-"+tc.name))
			if !errors.Is(err, ErrRechargeSKUUnsupported) {
				t.Fatalf("err = %v, want ErrRechargeSKUUnsupported", err)
			}
			if channel.verifyCalls == 0 {
				t.Fatal("test candidate must call account verification")
			}
			if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
				t.Fatalf("rejected new order created records: orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
			}
			assertOldOrderUntouched(t, f, old.ID)
			if cards := f.reservedCards(t); len(cards) != 1 {
				t.Fatalf("reserved cards = %d, want only old order card", len(cards))
			}
		})
	}
}

func TestMockOrderInTransactionAuthorizeRejectsBeforeCancelAndClaim(t *testing.T) {
	f, channel, _ := newMockOrderFixture(t)
	old := seedOldPendingOrder(t, f)
	f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-tx-authorize")
	channel.authorizeErr = gptcontract.ErrTestAccountNotAllowed

	_, err := f.svc.CreateRechargeOrder(mockInputForSecondSession(f, "mock-tx-authorize"))
	if !errors.Is(err, ErrRechargeSKUUnsupported) {
		t.Fatalf("err = %v, want ErrRechargeSKUUnsupported", err)
	}
	if channel.verifyCalls != 1 || channel.allowCalls != 1 || channel.authorizeCalls != 1 {
		t.Fatalf("external checks before tx=%d/%d, tx auth=%d",
			channel.verifyCalls, channel.allowCalls, channel.authorizeCalls)
	}
	if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
		t.Fatalf("transaction rollback left records: orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
	}
	assertOldOrderUntouched(t, f, old.ID)
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("reserved cards = %d, want only old card", len(cards))
	}
}

func TestMockOrderSKUCodeAndIDUseSameTestGate(t *testing.T) {
	t.Run("code", func(t *testing.T) {
		f, channel, _ := newMockOrderFixture(t)
		f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-code-id-gate")
		channel.allowErr = gptcontract.ErrTestAccountNotAllowed

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-code-gate", "buyer@example.test"))
		if !errors.Is(err, ErrRechargeSKUUnsupported) {
			t.Fatalf("code err = %v", err)
		}
		if channel.verifyCalls != 1 || channel.allowCalls != 1 {
			t.Fatalf("verify=%d allow=%d, want 1/1", channel.verifyCalls, channel.allowCalls)
		}
	})

	t.Run("numeric_id", func(t *testing.T) {
		f, channel, _ := newMockOrderFixture(t)
		mockID := f.skus[gptcontract.TestSKUCode].ID
		f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-id-gate")
		channel.allowErr = gptcontract.ErrTestAccountNotAllowed

		_, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(mockID, "mock-id-gate", "buyer@example.test"))
		if !errors.Is(err, ErrRechargeSKUUnsupported) {
			t.Fatalf("sku_id err = %v", err)
		}
		if channel.verifyCalls != 1 || channel.allowCalls != 1 {
			t.Fatalf("verify=%d allow=%d, want 1/1", channel.verifyCalls, channel.allowCalls)
		}
	})
}

func TestMockOrderCandidateDependencyFailuresFailClosed(t *testing.T) {
	t.Run("numeric_sku_lookup_missing_is_not_candidate", func(t *testing.T) {
		f, channel, _ := newMockOrderFixture(t)
		mockID := f.skus[gptcontract.TestSKUCode].ID
		if err := f.db.Delete(&productdomain.ProductSKU{}, mockID).Error; err != nil {
			t.Fatalf("delete mock sku: %v", err)
		}

		_, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(mockID, "mock-missing-sku-id", "buyer@example.test"))
		if err == nil {
			t.Fatal("missing numeric SKU must fail transaction validation")
		}
		if channel.verifyCalls != 0 || channel.allowCalls != 0 {
			t.Fatalf("missing numeric SKU must not become a test-channel candidate: verify=%d allow=%d",
				channel.verifyCalls, channel.allowCalls)
		}
	})

	t.Run("idempotency_lookup_unwired", func(t *testing.T) {
		f, channel, _ := newMockOrderFixture(t)
		f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-no-lookup")
		f.svc.SetRechargeTaskLookup(nil)

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-no-lookup", "buyer@example.test"))
		if !errors.Is(err, ErrRechargeSKUUnsupported) {
			t.Fatalf("err = %v, want ErrRechargeSKUUnsupported", err)
		}
		if channel.verifyCalls != 0 {
			t.Fatalf("verify calls = %d, want zero after idempotency dependency failure", channel.verifyCalls)
		}
	})
}

func TestRealRechargeTiersDoNotRunTestCandidateChecks(t *testing.T) {
	for _, code := range []string{"PLUS", "PRO5", "PRO20", "PRO50"} {
		t.Run(code, func(t *testing.T) {
			f, channel, lookup := newMockOrderFixture(t)
			f.addInternalCard(t, code, "fp-real-tier-"+code)
			gate := &recordingAccountGate{err: gptcontract.ErrAccountCheckUnavailable}
			f.svc.SetRechargeAccountChecker(gate)

			_, err := f.svc.CreateRechargeOrder(f.checkoutInput(code, "real-"+code, "buyer@example.test"))
			if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
				t.Fatalf("err = %v, want legacy account gate error", err)
			}
			if channel.verifyCalls != 0 || channel.allowCalls != 0 || channel.authorizeCalls != 0 {
				t.Fatalf("real tier ran test channel: verify=%d allow=%d auth=%d",
					channel.verifyCalls, channel.allowCalls, channel.authorizeCalls)
			}
			if lookup.calls != 0 {
				t.Fatalf("real tier ran external test idempotency precheck: %d", lookup.calls)
			}
			if gate.calls != 1 {
				t.Fatalf("legacy account gate calls = %d, want 1", gate.calls)
			}
		})
	}
}

func TestTestChannelSettersIgnoreNilService(t *testing.T) {
	var svc *OrderService
	svc.SetRechargeTestChannel(&fakeTestChannel{})
	svc.SetRechargeTaskLookup(&countingTaskLookup{})
}

func TestMockOrderIdempotencyLookupErrorFailsClosed(t *testing.T) {
	f, channel, lookup := newMockOrderFixture(t)
	f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-lookup-error")
	lookup.err = errors.New("idempotency store unavailable")

	_, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-lookup-error", "buyer@example.test"))
	if !errors.Is(err, ErrRechargeSKUUnsupported) {
		t.Fatalf("err = %v, want fail-closed unsupported sentinel", err)
	}
	if channel.verifyCalls != 0 || channel.allowCalls != 0 {
		t.Fatalf("external lookup failure must stop before account/quota checks: verify=%d allow=%d",
			channel.verifyCalls, channel.allowCalls)
	}
	if f.countOrders(t) != 0 || f.countTasks(t) != 0 {
		t.Fatalf("lookup failure created records: orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
	}
}

func TestExistingMockOrderCancelAndQueryWorkWhenChannelClosed(t *testing.T) {
	f, channel, _ := newMockOrderFixture(t)
	f.addInternalCard(t, gptcontract.TestSKUCode, "fp-mock-cancel-query")

	order, err := f.svc.CreateRechargeOrder(f.checkoutInput(gptcontract.TestSKUCode, "mock-existing-cancel", "buyer@example.test"))
	if err != nil {
		t.Fatalf("create mock order failed: %v", err)
	}
	channel.ready = false
	channel.verifyErr = gptcontract.ErrTestChannelUnavailable
	channel.allowErr = gptcontract.ErrTestChannelUnavailable

	canceled, err := f.svc.CancelOrder(order.ID, 0)
	if err != nil {
		t.Fatalf("cancel existing mock order failed: %v", err)
	}
	if canceled.Status != constants.OrderStatusCanceled {
		t.Fatalf("canceled status = %q", canceled.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("cancel must release reserved card, remaining=%d", len(cards))
	}

	queried, err := f.svc.GetOrderByUser(order.ID, 0)
	if err != nil {
		t.Fatalf("query canceled mock order failed: %v", err)
	}
	if queried.Status != constants.OrderStatusCanceled || queried.ID != order.ID {
		t.Fatalf("queried order mismatch: %+v", queried)
	}
	records, err := f.svc.BuildLocalRefundRecordsForOrder(queried)
	if err != nil {
		t.Fatalf("build local refund records failed: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("newly canceled unpaid order has unexpected refund records: %d", len(records))
	}
	if channel.verifyCalls != 1 {
		t.Fatalf("cancel/query must not invoke test verification, calls=%d", channel.verifyCalls)
	}
}

func newMockOrderFixture(t *testing.T) (rechargeFixture, *fakeTestChannel, *countingTaskLookup) {
	t.Helper()
	f := newRechargeFixture(t, 15, nil, nil)
	f.addMockSKU(t)
	lookup := &countingTaskLookup{
		inner: gptgormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
	}
	f.svc.SetRechargeTaskLookup(lookup)
	channel := &fakeTestChannel{
		ready:    true,
		identity: gptcontract.AccountIdentity{AccountID: "mock-account-1", Email: "buyer@example.test"},
	}
	f.svc.SetRechargeTestChannel(channel)
	f.svc.SetRechargeAccountChecker(&recordingAccountGate{err: nil})
	return f, channel, lookup
}

func seedOldPendingOrder(t *testing.T, f rechargeFixture) *orderdomain.Order {
	t.Helper()
	f.addInternalCard(t, "PLUS", "fp-old-pending-"+t.Name())
	seedSession(t, f.db, seedSessionRef2, "browser-digest-001")
	old, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "old-pending-"+t.Name(), "buyer@example.test"))
	if err != nil {
		t.Fatalf("seed old pending order failed: %v", err)
	}
	return old
}

func mockInputForSecondSession(f rechargeFixture, requestKey string) gptcontract.CheckoutInput {
	input := f.checkoutInput(gptcontract.TestSKUCode, requestKey, "buyer@example.test")
	input.SessionRef = seedSessionRef2
	return input
}

func assertOldOrderUntouched(t *testing.T, f rechargeFixture, oldID uint) {
	t.Helper()
	old := f.reloadOrder(t, oldID)
	if old.Status != constants.OrderStatusPendingPayment {
		t.Fatalf("old order status = %q, want pending after rejected new order", old.Status)
	}
	task := f.loadTask(t, oldID)
	if task.Status != gptdomain.StatusPendingPayment || task.PendingSlot == nil {
		t.Fatalf("old task was changed: status=%s slot=%v", task.Status, task.PendingSlot)
	}
}
