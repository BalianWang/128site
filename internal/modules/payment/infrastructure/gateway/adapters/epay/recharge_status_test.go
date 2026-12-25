package epayadapter

// 缺陷 18 验收（适配器层）：同一个合法签名下，只有 ZPay 契约成功值
// （TRADE_SUCCESS）能被上层当成功处理；TRADE_FINISHED 只是"渠道自称已完成"，
// 适配器必须原样回传状态，绝不能把它改写成成功值——成功语义只由应用层裁决。

import (
	"testing"

	"github.com/dujiao-next/internal/constants"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

func rechargeStatusTestCfg() jsonmap.JSON {
	return jsonmap.JSON{
		"gateway_url":  "https://epay.example.com",
		"epay_version": "v1",
		"merchant_id":  "1001",
		"merchant_key": "k-1",
		"notify_url":   "https://api.example.com/notify",
		"return_url":   "https://shop.example.com/return",
		"sign_type":    "MD5",
	}
}

func signedRechargeCallback(status string) map[string][]string {
	return signEpayV1AdapterCallbackForm(map[string]string{
		"pid":          "1001",
		"out_trade_no": "RGP-STATUS",
		"trade_no":     "T-STATUS",
		"type":         constants.PaymentChannelTypeAlipay,
		"trade_status": status,
		"money":        "100.00",
		"timestamp":    "1721206072",
	}, "k-1")
}

// TestReviewEpayRechargeStatusPassthrough 合法签名下两个值的处理：
// TRADE_SUCCESS 是契约成功值，TRADE_FINISHED 只能原样透传给应用层待核。
func TestReviewEpayRechargeStatusPassthrough(t *testing.T) {
	verifier, ok := NewEpayAdapter().(paymentcontract.EpayRechargeVerifier)
	if !ok {
		t.Fatal("epayAdapter must implement paymentcontract.EpayRechargeVerifier")
	}
	cfg := rechargeStatusTestCfg()

	success, err := verifier.VerifyRecharge(cfg, signedRechargeCallback(constants.EpayTradeStatusSuccess))
	if err != nil {
		t.Fatalf("TRADE_SUCCESS rejected: %v", err)
	}
	if success.Status != constants.EpayTradeStatusSuccess {
		t.Fatalf("status=%q, want %q", success.Status, constants.EpayTradeStatusSuccess)
	}

	finished, err := verifier.VerifyRecharge(cfg, signedRechargeCallback(constants.AlipayTradeStatusFinished))
	if err != nil {
		// 允许适配器直接拒绝；但若接受，必须保留原状态，不得改写成成功值。
		t.Logf("TRADE_FINISHED rejected at adapter layer: %v", err)
		return
	}
	if finished.Status != constants.AlipayTradeStatusFinished {
		t.Fatalf("status rewritten to %q, must stay %q", finished.Status, constants.AlipayTradeStatusFinished)
	}
	if finished.Status == constants.EpayTradeStatusSuccess {
		t.Fatal("adapter rewrote TRADE_FINISHED into contract success")
	}
}
