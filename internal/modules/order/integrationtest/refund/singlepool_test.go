package refund_test

// R03 验收（第三轮上线复核 / 缺陷 N15 残留）：单连接池下退款全程不得再向连接池要第二条连接。
//
// 硬指标不是"能跑完"，而是连接池的 WaitCount 不增：
//   - 调大连接池是把问题藏起来，不是修；
//   - 把事务内的读挪到事务外会丢掉事务快照，
//   - 唯一正确的做法是让事务内的读复用同一条事务连接。
// 因此本用例同时跑"认领 + 落账"两步，覆盖 refundAmountsFor 的两条调用路径。

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	refundapp "github.com/dujiao-next/internal/modules/order/application/refund"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
)

// newSinglePoolRefundService 用真实 settings 仓储装配退款服务：窗口配置读的是 settings
// 自己的连接，因此这条路径同样必须证明"零等待"，不能只测不读配置的异常款路径。
func newSinglePoolRefundService(db *gorm.DB) *refundapp.RechargeRefundService {
	orderStore := ordergormstore.New(db, testRechargeRefundSecret).
		WithPaymentTxStore(func(tx *gorm.DB) ordercontract.PaymentReader {
			return paymentgormstore.New(tx, testRechargeRefundSecret)
		})
	return refundapp.NewRechargeRefundService(refundapp.RechargeRefundOptions{
		OrderStore: orderStore,
		Payments:   paymentgormstore.New(db, testRechargeRefundSecret),
		Settings:   settingsapp.NewService(settingsstore.New(db), config.OrderConfig{}),
		Now:        func() time.Time { return time.Now().UTC().Truncate(time.Second) },
	})
}

func TestRechargeRefundSinglePoolNeverAsksForSecondConnection(t *testing.T) {
	db := setupRechargeRefundDB(t)
	receipt := seedExceptionReceipt(t, db)

	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	before := pool.Stats().WaitCount

	fx := newRechargeRefundFixture(t, db)
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund on single-connection pool: waits=%d err=%v",
			pool.Stats().WaitCount-before, err)
	}
	loaded := loadReceipt(t, db, receipt.ID)
	proof := refundProofFor(loaded, 7, decimal.NewFromInt(100), "RF-EPAY-SINGLE")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm refund on single-connection pool: waits=%d err=%v",
			pool.Stats().WaitCount-before, err)
	}
	if waited := pool.Stats().WaitCount - before; waited != 0 {
		t.Fatalf("refund asked the pool for a second connection %d time(s)", waited)
	}

	settled := loadReceipt(t, db, receipt.ID)
	if settled.Disposition != gptcontract.ReceiptDispositionRefunded {
		t.Fatalf("disposition=%s, want refunded", settled.Disposition)
	}
}

// 同一硬指标覆盖"已归属正常实收"这条路径：它在认领时还要读退款时间窗配置，
// 配置读的是 settings 仓储（又一条连接），因此这条路径同样必须零等待。
func TestRechargeRefundAttributedSinglePoolNeverAsksForSecondConnection(t *testing.T) {
	db := setupRechargeRefundDB(t)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		Disposition:   gptdomain.ReceiptDispositionAttributed,
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(102),
	})

	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	before := pool.Stats().WaitCount

	svc := newSinglePoolRefundService(db)
	if _, err := svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin attributed refund on single-connection pool: waits=%d err=%v",
			pool.Stats().WaitCount-before, err)
	}
	if waited := pool.Stats().WaitCount - before; waited != 0 {
		t.Fatalf("attributed refund asked the pool for a second connection %d time(s)", waited)
	}
}
