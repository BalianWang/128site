package presenter

import (
	"encoding/json"
	"testing"
	"time"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
)

func TestPaymentPresentersExposeCreatedAt(t *testing.T) {
	createdAt := time.Date(2026, 12, 29, 10, 30, 45, 123456789, time.UTC)
	payment := &paymentdomain.Payment{
		ID:        7,
		CreatedAt: createdAt,
	}
	channel := &paymentdomain.PaymentChannel{ID: 3, Name: "WeChat Pay"}

	createResp := NewCreatePaymentResp(&CreatePaymentResultView{
		Payment: payment,
		Channel: channel,
	})
	if !createResp.CreatedAt.Equal(createdAt) {
		t.Fatalf("create CreatedAt = %s, want %s", createResp.CreatedAt, createdAt)
	}

	createData, err := json.Marshal(createResp)
	if err != nil {
		t.Fatalf("marshal create response: %v", err)
	}
	var createRaw map[string]json.RawMessage
	if err := json.Unmarshal(createData, &createRaw); err != nil {
		t.Fatalf("decode create response JSON: %v", err)
	}
	createCreatedAtRaw, ok := createRaw["created_at"]
	if !ok {
		t.Fatalf("create response JSON does not contain created_at: %s", createData)
	}
	var createCreatedAt time.Time
	if err := json.Unmarshal(createCreatedAtRaw, &createCreatedAt); err != nil {
		t.Fatalf("parse create created_at %s: %v", createCreatedAtRaw, err)
	}
	if !createCreatedAt.Equal(createdAt) {
		t.Fatalf("JSON created_at = %s, want %s", createCreatedAt, createdAt)
	}

	latestResp := NewLatestPaymentResp(payment, "ORDER-1")
	if !latestResp.CreatedAt.Equal(createdAt) {
		t.Fatalf("latest CreatedAt = %s, want %s", latestResp.CreatedAt, createdAt)
	}
	latestData, err := json.Marshal(latestResp)
	if err != nil {
		t.Fatalf("marshal latest response: %v", err)
	}
	var latestRaw map[string]json.RawMessage
	if err := json.Unmarshal(latestData, &latestRaw); err != nil {
		t.Fatalf("decode latest response JSON: %v", err)
	}
	latestCreatedAtRaw, ok := latestRaw["created_at"]
	if !ok {
		t.Fatalf("latest response JSON does not contain created_at: %s", latestData)
	}
	var latestCreatedAt time.Time
	if err := json.Unmarshal(latestCreatedAtRaw, &latestCreatedAt); err != nil {
		t.Fatalf("parse latest created_at %s: %v", latestCreatedAtRaw, err)
	}
	if !latestCreatedAt.Equal(createdAt) {
		t.Fatalf("latest JSON created_at = %s, want %s", latestCreatedAt, createdAt)
	}

	nilPaymentResp := NewCreatePaymentResp(&CreatePaymentResultView{})
	if !nilPaymentResp.CreatedAt.IsZero() {
		t.Fatalf("nil payment CreatedAt = %s, want zero time", nilPaymentResp.CreatedAt)
	}
	nilData, err := json.Marshal(nilPaymentResp)
	if err != nil {
		t.Fatalf("marshal nil-payment response: %v", err)
	}
	var nilRaw map[string]json.RawMessage
	if err := json.Unmarshal(nilData, &nilRaw); err != nil {
		t.Fatalf("decode nil-payment response JSON: %v", err)
	}
	if _, ok := nilRaw["created_at"]; !ok {
		t.Fatalf("zero created_at must still be serialized: %s", nilData)
	}
}
