package refund

import (
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupInFlightGrossDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:refund_inflight_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&orderdomain.Order{}, &gptdomain.Receipt{}, &gptdomain.Task{}, &paymentdomain.Payment{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

// 在途汇总排除已落账行：refunded / reversed / refund_cancelled 即使退款号未释放，
// 也不得重复计入在途口径；只有真正在途（attributed/exception 且退款号未释放）的行计入。
func TestInFlightRefundGrossExcludesSettledReceipts(t *testing.T) {
	db := setupInFlightGrossDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	parent := &orderdomain.Order{
		OrderNo:          "RGP-INFLIGHT-001",
		BizType:          constants.FulfillmentTypeGPTRecharge,
		Status:           constants.OrderStatusPaid,
		Currency:         "CNY",
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	mkReceipt := func(tradeNo string, amount int64, disposition string, refundNo *string) *gptdomain.Receipt {
		return &gptdomain.Receipt{
			Provider:        constants.PaymentProviderEpay,
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  tradeNo,
			GatewayOrderNo:  "RGP-GW-" + tradeNo,
			OrderID:         &parent.ID,
			Amount:          money.FromDecimal(decimal.NewFromInt(amount)),
			Currency:        "CNY",
			Disposition:     disposition,
			RefundRequestNo: refundNo,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
	}

	refundedNo := "RGP-RFD-A"
	inFlightNo := "RGP-RFD-B"
	cancelledNo := "RGP-RFD-C"
	seed := []*gptdomain.Receipt{
		mkReceipt("T-A", 50, gptcontract.ReceiptDispositionRefunded, &refundedNo),
		mkReceipt("T-B", 20, gptdomain.ReceiptDispositionAttributed, &inFlightNo),
		mkReceipt("T-C", 10, gptcontract.ReceiptDispositionRefundCancelled, &cancelledNo),
	}
	for _, r := range seed {
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("create receipt %s failed: %v", r.ChannelTradeNo, err)
		}
	}
	current := mkReceipt("T-D", 30, gptdomain.ReceiptDispositionAttributed, nil)
	if err := db.Create(current).Error; err != nil {
		t.Fatalf("create current receipt failed: %v", err)
	}

	svc := NewRechargeRefundService(RechargeRefundOptions{})
	rs := gptgormstore.New(db)
	inFlight, err := svc.inFlightRefundGross(rs, parent.ID, current.ID)
	if err != nil {
		t.Fatalf("inFlight gross failed: %v", err)
	}
	if !inFlight.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("inFlight gross=%s, want only in-flight B 20 (refunded A 50 / cancelled C 10 excluded)", inFlight.String())
	}
}
