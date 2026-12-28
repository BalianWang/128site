package settingsmessaging

import (
	"errors"
	"reflect"
	"testing"

	"github.com/dujiao-next/internal/shared/jsonmap"
)

func TestOrderEmailTemplateSettingDoesNotExposeCanceledScene(t *testing.T) {
	encoded := EncodeOrderEmailTemplateSetting(DefaultOrderEmailTemplateSetting())
	templates, ok := encoded["templates"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected encoded templates map, got %T", encoded["templates"])
	}
	if _, exists := templates["canceled"]; exists {
		t.Fatalf("canceled email scene must not be exposed")
	}

	// 旧版本保存的 canceled 字段应被安全忽略，并在下一次序列化时自然清除。
	templates["canceled"] = map[string]interface{}{
		"zh-CN": map[string]interface{}{"subject": "legacy", "body": "legacy"},
	}
	roundTrip := EncodeOrderEmailTemplateSetting(DecodeOrderEmailTemplateSetting(encoded, DefaultOrderEmailTemplateSetting()))
	roundTripTemplates, ok := roundTrip["templates"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected round-trip templates map, got %T", roundTrip["templates"])
	}
	if _, exists := roundTripTemplates["canceled"]; exists {
		t.Fatalf("legacy canceled email scene must be discarded")
	}
}

func paidStockShortageExpectedScene() OrderEmailSceneTemplate {
	return OrderEmailSceneTemplate{
		ZHCN: OrderEmailLocalizedTemplate{
			Subject: "已收到付款，订单正在人工处理",
			Body:    "我们已收到订单 {{order_no}} 的付款，但当前商品库存不足，暂时无法自动发货。请勿重复付款。已转人工处理，处理结果将通过邮件通知您。\n\n{{site_name}} 的网址：{{site_url}}",
		},
		ZHTW: OrderEmailLocalizedTemplate{
			Subject: "已收到付款，訂單正在人工處理",
			Body:    "我們已收到訂單 {{order_no}} 的付款，但當前商品庫存不足，暫時無法自動發貨。請勿重複付款。已轉人工處理，處理結果將透過郵件通知您。\n\n{{site_name}} 的網址：{{site_url}}",
		},
		ENUS: OrderEmailLocalizedTemplate{
			Subject: "Payment received — your order is being reviewed",
			Body:    "We received your payment for order {{order_no}}, but this item is currently out of stock, so it cannot be fulfilled automatically. Please do not pay again. Our team is handling it manually and will email you with the result.\n\n{{site_name}}'s Site URL: {{site_url}}",
		},
	}
}

func TestOrderEmailTemplateDefaultIncludesPaidStockShortage(t *testing.T) {
	want := paidStockShortageExpectedScene()
	defaults := DefaultOrderEmailTemplateSetting()

	if got := defaults.Templates.PaidStockShortage; !reflect.DeepEqual(got, want) {
		t.Fatalf("default paid_stock_shortage scene mismatch:\nwant=%#v\ngot =%#v", want, got)
	}

	// Normalize 仅做首尾空白裁剪，不应改变默认文案。
	if got := NormalizeOrderEmailTemplateSetting(defaults).Templates.PaidStockShortage; !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized default paid_stock_shortage scene mismatch:\nwant=%#v\ngot =%#v", want, got)
	}

	// 带首尾空白的自定义内容应被裁剪后保留。
	dirty := defaults
	dirty.Templates.PaidStockShortage.ZHCN.Subject = "  " + want.ZHCN.Subject + " "
	dirty.Templates.PaidStockShortage.ZHCN.Body = want.ZHCN.Body + "\n "
	normalized := NormalizeOrderEmailTemplateSetting(dirty)
	if got := normalized.Templates.PaidStockShortage; !reflect.DeepEqual(got, want) {
		t.Fatalf("trimmed paid_stock_shortage scene mismatch:\nwant=%#v\ngot =%#v", want, got)
	}
}

func TestOrderEmailTemplateValidatePaidStockShortageEmpty(t *testing.T) {
	locales := []struct {
		name    string
		subject *string
		body    *string
	}{
		{"zh-CN", nil, nil},
		{"zh-TW", nil, nil},
		{"en-US", nil, nil},
	}
	fields := []string{"subject", "body"}

	for _, locale := range locales {
		for _, field := range fields {
			cfg := DefaultOrderEmailTemplateSetting()
			scene := &cfg.Templates.PaidStockShortage
			var target *string
			switch locale.name {
			case "zh-CN":
				if field == "subject" {
					target = &scene.ZHCN.Subject
				} else {
					target = &scene.ZHCN.Body
				}
			case "zh-TW":
				if field == "subject" {
					target = &scene.ZHTW.Subject
				} else {
					target = &scene.ZHTW.Body
				}
			case "en-US":
				if field == "subject" {
					target = &scene.ENUS.Subject
				} else {
					target = &scene.ENUS.Body
				}
			}
			*target = ""

			if err := ValidateOrderEmailTemplateSetting(cfg); !errors.Is(err, ErrOrderEmailTemplateConfigInvalid) {
				t.Fatalf("%s %s: expected ErrOrderEmailTemplateConfigInvalid, got %v", locale.name, field, err)
			}
		}
	}
}

func TestOrderEmailTemplatePaidStockShortageEncodeDecodePatchRoundTrip(t *testing.T) {
	defaults := DefaultOrderEmailTemplateSetting()
	want := paidStockShortageExpectedScene()

	encoded := EncodeOrderEmailTemplateSetting(defaults)
	decoded := DecodeOrderEmailTemplateSetting(encoded, defaults)
	if !reflect.DeepEqual(decoded.Templates.PaidStockShortage, want) {
		t.Fatalf("decode lost paid_stock_shortage scene:\nwant=%#v\ngot =%#v", want, decoded.Templates.PaidStockShortage)
	}

	reEncoded := EncodeOrderEmailTemplateSetting(decoded)
	if !reflect.DeepEqual(reEncoded, encoded) {
		t.Fatalf("encode/decode/encode round trip mismatch:\nfirst =%#v\nsecond=%#v", encoded, reEncoded)
	}

	// 旧配置缺少 paid_stock_shortage 键时，逐语言回落默认模板，不影响其他场景。
	legacy := jsonmap.JSON{
		"templates": map[string]interface{}{
			"paid": map[string]interface{}{
				"zh-CN": map[string]interface{}{"subject": "自定义已支付主题", "body": "自定义已支付正文"},
			},
		},
	}
	legacyDecoded := DecodeOrderEmailTemplateSetting(legacy, defaults)
	if !reflect.DeepEqual(legacyDecoded.Templates.PaidStockShortage, want) {
		t.Fatalf("missing paid_stock_shortage key must fall back to default:\nwant=%#v\ngot =%#v", want, legacyDecoded.Templates.PaidStockShortage)
	}
	if legacyDecoded.Templates.Paid.ZHCN.Subject != "自定义已支付主题" {
		t.Fatalf("existing paid scene was not preserved: %#v", legacyDecoded.Templates.Paid)
	}

	// 未知字段不得在重新编码后污染配置。
	templatesMap, ok := encoded["templates"].(map[string]interface{})
	if !ok {
		t.Fatalf("encoded templates must be a map, got %T", encoded["templates"])
	}
	sceneMap, ok := templatesMap["paid_stock_shortage"].(map[string]interface{})
	if !ok {
		t.Fatalf("paid_stock_shortage scene must be a map, got %T", templatesMap["paid_stock_shortage"])
	}
	sceneMap["unknown_scene_field"] = "x"
	zhMap, ok := sceneMap["zh-CN"].(map[string]interface{})
	if !ok {
		t.Fatalf("zh-CN locale must be a map, got %T", sceneMap["zh-CN"])
	}
	zhMap["unknown_locale_field"] = "y"
	encoded["unknown_top_level"] = "z"

	cleaned := EncodeOrderEmailTemplateSetting(DecodeOrderEmailTemplateSetting(encoded, defaults))
	cleanedTemplates := cleaned["templates"].(map[string]interface{})
	cleanedScene := cleanedTemplates["paid_stock_shortage"].(map[string]interface{})
	if _, exists := cleanedScene["unknown_scene_field"]; exists {
		t.Fatalf("unknown scene field leaked through encode/decode")
	}
	cleanedZH := cleanedScene["zh-CN"].(map[string]interface{})
	if _, exists := cleanedZH["unknown_locale_field"]; exists {
		t.Fatalf("unknown locale field leaked through encode/decode")
	}
	if _, exists := cleaned["unknown_top_level"]; exists {
		t.Fatalf("unknown top-level field leaked through encode/decode")
	}

	// Patch 入口支持新场景，且未指定的语言/字段保持不变。
	patch := OrderEmailTemplateSettingPatch{
		Templates: &OrderEmailTemplatesPatch{
			PaidStockShortage: &OrderEmailSceneTemplatePatch{
				ZHCN: &OrderEmailLocalizedTemplatePatch{
					Subject: paidStockShortageStrPtr("新中文主题"),
					Body:    paidStockShortageStrPtr("新中文正文"),
				},
				ZHTW: &OrderEmailLocalizedTemplatePatch{
					Subject: paidStockShortageStrPtr("新繁體主題"),
					Body:    paidStockShortageStrPtr("新繁體正文"),
				},
				ENUS: &OrderEmailLocalizedTemplatePatch{
					Subject: paidStockShortageStrPtr("New English subject"),
					Body:    paidStockShortageStrPtr("New English body"),
				},
			},
		},
	}
	patched, err := ApplyOrderEmailTemplateSettingPatch(defaults, patch)
	if err != nil {
		t.Fatalf("apply paid_stock_shortage patch failed: %v", err)
	}
	if got := patched.Templates.PaidStockShortage.ZHCN; got.Subject != "新中文主题" || got.Body != "新中文正文" {
		t.Fatalf("zh-CN patch not applied: %#v", got)
	}
	if got := patched.Templates.PaidStockShortage.ZHTW; got.Subject != "新繁體主題" || got.Body != "新繁體正文" {
		t.Fatalf("zh-TW patch not applied: %#v", got)
	}
	if got := patched.Templates.PaidStockShortage.ENUS; got.Subject != "New English subject" || got.Body != "New English body" {
		t.Fatalf("en-US patch not applied: %#v", got)
	}
	if got := patched.Templates.Paid; !reflect.DeepEqual(got, defaults.Templates.Paid) {
		t.Fatalf("other scene paid was mutated by paid_stock_shortage patch: %#v", got)
	}

	// 仅空白正文的补丁应校验失败，且不返回部分更新结果。
	invalidPatch := OrderEmailTemplateSettingPatch{
		Templates: &OrderEmailTemplatesPatch{
			PaidStockShortage: &OrderEmailSceneTemplatePatch{
				ZHCN: &OrderEmailLocalizedTemplatePatch{Body: paidStockShortageStrPtr("   ")},
			},
		},
	}
	if _, err := ApplyOrderEmailTemplateSettingPatch(defaults, invalidPatch); !errors.Is(err, ErrOrderEmailTemplateConfigInvalid) {
		t.Fatalf("expected validation error for blank patched body, got %v", err)
	}
}

func paidStockShortageStrPtr(value string) *string {
	return &value
}
