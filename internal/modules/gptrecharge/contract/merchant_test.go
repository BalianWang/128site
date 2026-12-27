package contract

import (
	"errors"
	"strings"
	"testing"
)

// B03：安全证据必须同时留存 HTTP 状态与业务码，供人工复核追溯原始证据；
// 超时 / 无响应（status=0）不输出状态段。
func TestMerchantFailureErrorKeepsStatusAndCode(t *testing.T) {
	failure := &MerchantFailure{
		Kind:        ErrMerchantRejected,
		Reason:      MerchantReasonRejected,
		HTTPStatus:  422,
		Code:        42200,
		Correlation: "trace-1",
	}
	text := failure.Error()
	if !strings.Contains(text, "status=422") {
		t.Fatalf("error text must keep http status: %q", text)
	}
	if !strings.Contains(text, "code=42200") {
		t.Fatalf("error text must keep business code: %q", text)
	}
	if !strings.Contains(text, "correlation=trace-1") {
		t.Fatalf("error text must keep correlation: %q", text)
	}

	timeout := &MerchantFailure{Kind: ErrMerchantProtocol, Reason: MerchantReasonNon2xx, Code: 0}
	if strings.Contains(timeout.Error(), "status=") {
		t.Fatalf("zero http status must not be emitted: %q", timeout.Error())
	}
	if !errors.Is(failure, ErrMerchantRejected) {
		t.Fatal("Unwrap must preserve ErrMerchantRejected")
	}
}
