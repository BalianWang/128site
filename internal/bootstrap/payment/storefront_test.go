package paymentbootstrap

import (
	"context"
	"testing"

	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymenttransport "github.com/dujiao-next/internal/modules/payment/transport/http"
)

func TestCreatePaymentInputFromTransportMapsForceNew(t *testing.T) {
	input := paymenttransport.CreatePaymentInput{
		OrderID:       11,
		ChannelID:     22,
		UseBalance:    true,
		ClientIP:      "127.0.0.1",
		Context:       context.Background(),
		RequestScheme: "https",
		ForceNew:      true,
	}

	got := createPaymentInputFromTransport(input)
	want := paymentapp.CreatePaymentInput{
		OrderID:       input.OrderID,
		ChannelID:     input.ChannelID,
		UseBalance:    input.UseBalance,
		ClientIP:      input.ClientIP,
		Context:       input.Context,
		RequestScheme: input.RequestScheme,
		ForceNew:      true,
	}
	if got != want {
		t.Fatalf("mapped input = %+v, want %+v", got, want)
	}

	defaultInput := createPaymentInputFromTransport(paymenttransport.CreatePaymentInput{
		Context: context.Background(),
	})
	if defaultInput.ForceNew {
		t.Fatalf("default ForceNew = true, want false")
	}
}
