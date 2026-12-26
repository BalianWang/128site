package refund_test

import (
	"context"
	"testing"
	"time"
)

func TestReview94SinglePool(t *testing.T) {
	db := setupRechargeRefundDB(t)
	r := seedExceptionReceipt(t, db)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	before := pool.Stats().WaitCount
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	fx := newRechargeRefundFixture(t, db.WithContext(ctx))
	if _, err := fx.svc.BeginRefund(r.ID, 7); err != nil {
		t.Fatalf("refund failed, connection waits=%d err=%v", pool.Stats().WaitCount-before, err)
	}
}
