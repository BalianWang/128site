package gpthttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

type fakeRefundService struct {
	called bool
	proof  gptcontract.RefundProof
	err    error
}

func (f *fakeRefundService) BeginRefund(receiptID, adminID uint) (string, error) {
	return "RR-1", nil
}

func (f *fakeRefundService) ConfirmRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	f.called, f.proof = true, proof
	return f.err
}

func (f *fakeRefundService) RecordReversal(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	f.called, f.proof = true, proof
	return f.err
}

func (f *fakeRefundService) ResolveUnpaidRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error {
	f.called, f.proof = true, proof
	return f.err
}

func refundRouter(handler *AdminHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("admin_id", uint(7))
		c.Next()
	})
	router.POST("/gpt-recharge/receipts/:id/confirm-refund", handler.ConfirmRefund)
	router.POST("/gpt-recharge/receipts/:id/reversal", handler.RecordReversal)
	router.POST("/gpt-recharge/receipts/:id/resolve-unpaid-refund", handler.ResolveUnpaidRefund)
	return router
}

func postRefund(router *gin.Engine, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestAdminRefundAmountParsedIntoProof(t *testing.T) {
	endpoints := []struct {
		name string
		path string
	}{
		{"confirm-refund", "/gpt-recharge/receipts/11/confirm-refund"},
		{"reversal", "/gpt-recharge/receipts/11/reversal"},
		{"resolve-unpaid-refund", "/gpt-recharge/receipts/11/resolve-unpaid-refund"},
	}
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			refunds := &fakeRefundService{}
			handler := NewAdminHandler(&fakeAdminReadStore{}, nil, &fakeRevealer{}, &fakeRevealAuditor{}, refunds, nil, nil, nil, nil, nil, nil)
			router := refundRouter(handler)

			body := `{"refund_request_no":"RR-1","original_trade_no":"trade-1","amount":"100.00","currency":"cny","evidence_ref":"ev-1"}`
			rec := postRefund(router, ep.path, body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !refunds.called {
				t.Fatal("refund service must be called")
			}
			want := money.FromDecimal(decimal.NewFromFloat(100))
			if !refunds.proof.Amount.Decimal.Equal(want.Decimal) {
				t.Fatalf("proof.Amount=%s, want %s", refunds.proof.Amount.String(), want.String())
			}
			if refunds.proof.Currency != "CNY" {
				t.Fatalf("proof.Currency=%q, want CNY", refunds.proof.Currency)
			}
		})
	}
}

func TestAdminRefundRejectsInvalidAmount(t *testing.T) {
	endpoints := []struct {
		name string
		path string
	}{
		{"confirm-refund", "/gpt-recharge/receipts/11/confirm-refund"},
		{"reversal", "/gpt-recharge/receipts/11/reversal"},
		{"resolve-unpaid-refund", "/gpt-recharge/receipts/11/resolve-unpaid-refund"},
	}
	cases := []struct {
		name string
		body string
	}{
		{"empty amount", `{"original_trade_no":"t-1","currency":"CNY"}`},
		{"zero amount", `{"original_trade_no":"t-1","amount":"0","currency":"CNY"}`},
		{"negative amount", `{"original_trade_no":"t-1","amount":"-10.00","currency":"CNY"}`},
		{"non-numeric amount", `{"original_trade_no":"t-1","amount":"abc","currency":"CNY"}`},
		// 1e2 数值上等于 100，但指数写法不属定点口径：金额入参一律拒绝，不静默换算。
		{"exponent amount", `{"original_trade_no":"t-1","amount":"1e2","currency":"CNY"}`},
		{"three fraction digits", `{"original_trade_no":"t-1","amount":"100.001","currency":"CNY"}`},
		{"thousands separator", `{"original_trade_no":"t-1","amount":"1,000.00","currency":"CNY"}`},
		{"empty currency", `{"original_trade_no":"t-1","amount":"100.00"}`},
	}
	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				refunds := &fakeRefundService{}
				handler := NewAdminHandler(&fakeAdminReadStore{}, nil, &fakeRevealer{}, &fakeRevealAuditor{}, refunds, nil, nil, nil, nil, nil, nil)
				router := refundRouter(handler)
				rec := postRefund(router, ep.path, tc.body)
				if got := decodeStatus(t, rec); got != http.StatusBadRequest {
					t.Fatalf("status=%d body=%s, want 400", got, rec.Body.String())
				}
				if refunds.called {
					t.Fatal("invalid amount must not reach refund service")
				}
			})
		}
	}
}

func TestAdminRefundMismatchReturnsBusinessError(t *testing.T) {
	endpoints := []struct {
		name string
		path string
	}{
		{"confirm-refund", "/gpt-recharge/receipts/11/confirm-refund"},
		{"reversal", "/gpt-recharge/receipts/11/reversal"},
		{"resolve-unpaid-refund", "/gpt-recharge/receipts/11/resolve-unpaid-refund"},
	}
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			refunds := &fakeRefundService{err: gptcontract.ErrRefundProofInvalid}
			handler := NewAdminHandler(&fakeAdminReadStore{}, nil, &fakeRevealer{}, &fakeRevealAuditor{}, refunds, nil, nil, nil, nil, nil, nil)
			router := refundRouter(handler)

			body := `{"original_trade_no":"t-1","amount":"100.00","currency":"CNY"}`
			rec := postRefund(router, ep.path, body)
			if got := decodeStatus(t, rec); got != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s, want 400 business error", got, rec.Body.String())
			}
			if !refunds.called {
				t.Fatal("service must be called with parsed amount on mismatch")
			}
		})
	}
}
