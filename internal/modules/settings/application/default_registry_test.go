package settingsapp

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	settingscontract "github.com/dujiao-next/internal/modules/settings/contract"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	settingsmessaging "github.com/dujiao-next/internal/modules/settings/schema/messaging"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

func TestDefaultSettingRegistryCoversLegacyNormalizedKeys(t *testing.T) {
	want := []string{
		constants.SettingKeyAffiliateConfig,
		constants.SettingKeyCallbackRoutesConfig,
		constants.SettingKeyDashboardConfig,
		constants.SettingKeyGoogleAuthConfig,
		constants.SettingKeyHomeAnnouncement,
		constants.SettingKeyNavConfig,
		constants.SettingKeyNotificationCenterConfig,
		constants.SettingKeyOrderConfig,
		constants.SettingKeyOrderRiskControlConfig,
		constants.SettingKeyPaymentConfig,
		constants.SettingKeyPaymentRecoveryConfig,
		constants.SettingKeyRegistrationConfig,
		constants.SettingKeySiteConfig,
		constants.SettingKeyTelegramAuthConfig,
		constants.SettingKeyTelegramBotConfig,
		constants.SettingKeyUpstreamSyncConfig,
		constants.SettingKeyWalletConfig,
	}

	if got := defaultSettingRegistry.Keys(); !reflect.DeepEqual(got, want) {
		t.Fatalf("default registry keys mismatch\nwant: %#v\n got: %#v", want, got)
	}
}

func TestSettingServiceUpdateWithEffectsDescribesCacheImpact(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		value      map[string]interface{}
		wantEffect Effect
	}{
		{
			name:       "google auth config invalidates public cache",
			key:        constants.SettingKeyGoogleAuthConfig,
			value:      map[string]interface{}{"enabled": true, "client_id": "client.apps.googleusercontent.com"},
			wantEffect: EffectInvalidatePublicConfigCache,
		},
		{
			name:       "site config invalidates public cache",
			key:        constants.SettingKeySiteConfig,
			value:      map[string]interface{}{},
			wantEffect: EffectInvalidatePublicConfigCache,
		},
		{
			name:       "wallet config is effect only",
			key:        constants.SettingKeyWalletConfig,
			value:      map[string]interface{}{constants.SettingFieldWalletOnlyPayment: true},
			wantEffect: EffectInvalidatePublicConfigCache,
		},
		{
			name:       "callback routes invalidate route cache",
			key:        constants.SettingKeyCallbackRoutesConfig,
			value:      map[string]interface{}{constants.SettingFieldPaymentCallback: "/api/custom/callback"},
			wantEffect: EffectInvalidateCallbackRoutesCache,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repo := newMockSettingRepo()
			service := NewService(repo)
			result, err := service.UpdateWithEffects(test.key, test.value)
			if err != nil {
				t.Fatalf("update setting: %v", err)
			}
			if !result.HasEffect(test.wantEffect) {
				t.Fatalf("expected effect %q, got %#v", test.wantEffect, result.Effects)
			}
		})
	}

	repo := newMockSettingRepo()
	service := NewService(repo)
	result, err := service.UpdateWithEffects("custom_extension_config", map[string]interface{}{"enabled": true})
	if err != nil {
		t.Fatalf("update unknown setting: %v", err)
	}
	if len(result.Effects) != 0 {
		t.Fatalf("unknown setting emitted effects: %#v", result.Effects)
	}
}

func TestSettingServiceUpdateKeepsUnknownKeyPassThroughBehavior(t *testing.T) {
	repo := newMockSettingRepo()
	service := NewService(repo)
	input := map[string]interface{}{
		"nested": map[string]interface{}{"enabled": true},
		"count":  float64(3),
	}

	got, err := service.Update("custom_extension_config", input)
	if err != nil {
		t.Fatalf("update unknown setting: %v", err)
	}
	if !reflect.DeepEqual(got, jsonmap.JSON(input)) {
		t.Fatalf("unknown setting changed during pass-through: %#v", got)
	}
	if saved := repo.store["custom_extension_config"]; !reflect.DeepEqual(saved, jsonmap.JSON(input)) {
		t.Fatalf("unknown setting persisted with a different shape: %#v", saved)
	}
}

func TestPaymentFeeConfigDefaultsSafeAndNormalizesSwitches(t *testing.T) {
	repo := newMockSettingRepo()
	service := NewService(repo)

	if got := service.GetPaymentFeeConfig(); got != (PaymentFeeConfig{}) {
		t.Fatalf("default payment fee config must be safe: %#v", got)
	}

	stored, err := service.Update(constants.SettingKeyPaymentConfig, map[string]interface{}{
		constants.SettingFieldCustomerFeeEnabled:         "true",
		constants.SettingFieldReuseLegacyOrderFeePayment: 1,
		"unexpected": true,
	})
	if err != nil {
		t.Fatalf("update payment fee config: %v", err)
	}
	want := jsonmap.JSON{
		constants.SettingFieldCustomerFeeEnabled:         true,
		constants.SettingFieldReuseLegacyOrderFeePayment: true,
	}
	if !reflect.DeepEqual(stored, want) {
		t.Fatalf("normalized payment config mismatch: %#v", stored)
	}
	if got := service.GetPaymentFeeConfig(); got != (PaymentFeeConfig{CustomerFeeEnabled: true, ReuseLegacyOrderFeePayment: true}) {
		t.Fatalf("payment fee config mismatch: %#v", got)
	}
}

func TestDefaultPaymentChannelID(t *testing.T) {
	s := NewService(newMockSettingRepo())
	if id, err := s.DefaultPaymentChannelID(); err != nil || id != 0 {
		t.Fatalf("unset: %d %v", id, err)
	}
	for _, value := range []any{uint(2), float64(2)} {
		if _, err := s.Update(constants.SettingKeyCheckoutConfig, map[string]interface{}{constants.SettingFieldDefaultPaymentChannelID: value}); err != nil {
			t.Fatal(err)
		}
		if id, err := s.DefaultPaymentChannelID(); err != nil || id != 2 {
			t.Fatalf("stored: %d %v", id, err)
		}
	}
}

// failingSettingStore 用于模拟 GetByKey/Upsert 错误；未注入错误时委托底层仓储。
type failingSettingStore struct {
	settingscontract.Store
	getErr    error
	getValue  jsonmap.JSON
	getFound  bool
	upsertErr error
}

func (s *failingSettingStore) GetByKey(key string) (jsonmap.JSON, bool, error) {
	if s.getErr != nil {
		return nil, false, s.getErr
	}
	if s.Store != nil {
		return s.Store.GetByKey(key)
	}
	return s.getValue, s.getFound, nil
}

func (s *failingSettingStore) Upsert(key string, value jsonmap.JSON) (jsonmap.JSON, error) {
	if s.upsertErr != nil {
		return nil, s.upsertErr
	}
	if s.Store != nil {
		return s.Store.Upsert(key, value)
	}
	return value, nil
}

func newPaymentRecoveryTestService(t *testing.T) *Service {
	t.Helper()

	dsn := fmt.Sprintf(
		"file:payment_recovery_%d?mode=memory&cache=shared",
		time.Now().UnixNano(),
	)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&settingsstore.SettingRecord{}); err != nil {
		t.Fatalf("migrate settings table: %v", err)
	}

	return NewService(settingsstore.New(db))
}

func TestGetLatePaymentAutoRecoverEnabledDefaultsFalse(t *testing.T) {
	var nilService *Service
	if enabled, err := nilService.GetLatePaymentAutoRecoverEnabled(); err != nil || enabled {
		t.Fatalf("nil service must fail closed: enabled=%v err=%v", enabled, err)
	}

	service := newPaymentRecoveryTestService(t)
	if enabled, err := service.GetLatePaymentAutoRecoverEnabled(); err != nil || enabled {
		t.Fatalf("missing setting row must be disabled: enabled=%v err=%v", enabled, err)
	}

	if _, err := service.repo.Upsert(
		constants.SettingKeyPaymentRecoveryConfig,
		jsonmap.JSON{},
	); err != nil {
		t.Fatalf("upsert empty json: %v", err)
	}
	if enabled, err := service.GetLatePaymentAutoRecoverEnabled(); err != nil || enabled {
		t.Fatalf("empty json must be disabled: enabled=%v err=%v", enabled, err)
	}
}

func TestGetLatePaymentAutoRecoverEnabledReadsBoolean(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  bool
	}{
		{name: "string true", value: "true", want: true},
		{name: "boolean true", value: true, want: true},
		{name: "string false", value: "false", want: false},
		{name: "invalid string", value: "maybe", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			service := newPaymentRecoveryTestService(t)
			raw := jsonmap.JSON{
				constants.SettingFieldLatePaymentAutoRecover: tc.value,
			}
			if _, err := service.repo.Upsert(
				constants.SettingKeyPaymentRecoveryConfig,
				raw,
			); err != nil {
				t.Fatalf("upsert raw value: %v", err)
			}

			enabled, err := service.GetLatePaymentAutoRecoverEnabled()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if enabled != tc.want {
				t.Fatalf("enabled mismatch: got %v, want %v", enabled, tc.want)
			}
		})
	}

	t.Run("missing field", func(t *testing.T) {
		service := newPaymentRecoveryTestService(t)
		if _, err := service.repo.Upsert(
			constants.SettingKeyPaymentRecoveryConfig,
			jsonmap.JSON{"other_field": "x"},
		); err != nil {
			t.Fatalf("upsert unrelated field: %v", err)
		}
		if enabled, err := service.GetLatePaymentAutoRecoverEnabled(); err != nil || enabled {
			t.Fatalf("missing bool field must be disabled: enabled=%v err=%v", enabled, err)
		}
	})

	t.Run("repository error propagates", func(t *testing.T) {
		service := NewService(&failingSettingStore{getErr: errors.New("repository unavailable")})
		enabled, err := service.GetLatePaymentAutoRecoverEnabled()
		if err == nil {
			t.Fatalf("expected repository error, got enabled=%v", enabled)
		}
		if enabled {
			t.Fatalf("error path must fail closed: enabled=%v", enabled)
		}
	})
}

func TestNormalizePaymentRecoveryConfig(t *testing.T) {
	input := jsonmap.JSON{
		constants.SettingFieldLatePaymentAutoRecover: "1",
		"extra": "x",
	}
	want := jsonmap.JSON{
		constants.SettingFieldLatePaymentAutoRecover: true,
	}
	if got := NormalizePaymentRecoveryConfig(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized config mismatch\nwant: %#v\n got: %#v", want, got)
	}

	invalid := NormalizePaymentRecoveryConfig(jsonmap.JSON{
		constants.SettingFieldLatePaymentAutoRecover: "not-a-bool",
	})
	wantInvalid := jsonmap.JSON{
		constants.SettingFieldLatePaymentAutoRecover: false,
	}
	if !reflect.DeepEqual(invalid, wantInvalid) {
		t.Fatalf("invalid value must normalize to false\nwant: %#v\n got: %#v", wantInvalid, invalid)
	}

	service := NewService(newMockSettingRepo())
	result, err := service.UpdateWithEffects(
		constants.SettingKeyPaymentRecoveryConfig,
		map[string]any{
			constants.SettingFieldLatePaymentAutoRecover: "true",
			"extra": "x",
		},
	)
	if err != nil {
		t.Fatalf("update payment recovery config: %v", err)
	}
	if !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("update result mismatch\nwant: %#v\n got: %#v", want, result.Value)
	}
	if enabled, err := service.GetLatePaymentAutoRecoverEnabled(); err != nil || !enabled {
		t.Fatalf("getter after normalized update: enabled=%v err=%v", enabled, err)
	}
}

func TestOrderEmailTemplateSettingGetDefaultsAndDecode(t *testing.T) {
	wantDefault := settingsmessaging.DefaultOrderEmailTemplateSetting()

	var nilService *Service
	if got, err := nilService.GetOrderEmailTemplateSetting(); err != nil || !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("nil service: setting=%#v err=%v", got, err)
	}

	repo := newMockSettingRepo()
	service := NewService(repo)
	if got, err := service.GetOrderEmailTemplateSetting(); err != nil || !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("missing row: setting=%#v err=%v", got, err)
	}

	getErr := errors.New("order email template get failed")
	errorService := NewService(&failingSettingStore{getErr: getErr})
	if got, err := errorService.GetOrderEmailTemplateSetting(); !errors.Is(err, getErr) || !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("repository error: setting=%#v err=%v", got, err)
	}

	custom := wantDefault
	custom.Templates.PaidStockShortage.ZHCN.Subject = "自定义库存不足主题"
	custom.Templates.PaidStockShortage.ZHCN.Body = "自定义库存不足正文 {{order_no}}"
	custom.Templates.PaidStockShortage.ENUS.Subject = "Custom shortage subject"
	custom.GuestTip.ENUS = "Custom guest tip"
	encoded := settingsmessaging.EncodeOrderEmailTemplateSetting(custom)
	if _, err := repo.Upsert(constants.SettingKeyOrderEmailTemplateConfig, encoded); err != nil {
		t.Fatalf("seed encoded setting: %v", err)
	}

	got, err := service.GetOrderEmailTemplateSetting()
	if err != nil {
		t.Fatalf("get stored setting: %v", err)
	}
	wantDecoded := settingsmessaging.NormalizeOrderEmailTemplateSetting(custom)
	if !reflect.DeepEqual(got, wantDecoded) {
		t.Fatalf("decoded setting mismatch\nwant: %#v\n got: %#v", wantDecoded, got)
	}

	persisted, ok := repo.store[constants.SettingKeyOrderEmailTemplateConfig]
	if !ok {
		t.Fatal("order email template setting was not persisted")
	}
	templates, ok := persisted["templates"].(map[string]interface{})
	if !ok {
		t.Fatalf("templates map type = %T", persisted["templates"])
	}
	shortage, ok := templates["paid_stock_shortage"].(map[string]interface{})
	if !ok {
		t.Fatalf("paid_stock_shortage map type = %T", templates["paid_stock_shortage"])
	}
	zhCN, ok := shortage[constants.LocaleZhCN].(map[string]interface{})
	if !ok {
		t.Fatalf("zh-CN map type = %T", shortage[constants.LocaleZhCN])
	}
	if zhCN["subject"] != custom.Templates.PaidStockShortage.ZHCN.Subject ||
		zhCN["body"] != custom.Templates.PaidStockShortage.ZHCN.Body {
		t.Fatalf("persisted paid_stock_shortage values mismatch: %#v", zhCN)
	}
}

func TestOrderEmailTemplateSettingPatchPersistsPaidStockShortage(t *testing.T) {
	repo := newMockSettingRepo()
	service := NewService(repo)
	original := settingsmessaging.DefaultOrderEmailTemplateSetting()
	if _, err := repo.Upsert(
		constants.SettingKeyOrderEmailTemplateConfig,
		settingsmessaging.EncodeOrderEmailTemplateSetting(original),
	); err != nil {
		t.Fatalf("seed default setting: %v", err)
	}

	zhSubject := "  已收到付款，正在人工处理  "
	zhBody := "新的中文库存不足正文"
	enSubject := "New shortage subject"
	enBody := "New English shortage body"
	guestTip := "新的游客提示"
	patch := settingsmessaging.OrderEmailTemplateSettingPatch{
		Templates: &settingsmessaging.OrderEmailTemplatesPatch{
			PaidStockShortage: &settingsmessaging.OrderEmailSceneTemplatePatch{
				ZHCN: &settingsmessaging.OrderEmailLocalizedTemplatePatch{Subject: &zhSubject, Body: &zhBody},
				ENUS: &settingsmessaging.OrderEmailLocalizedTemplatePatch{Subject: &enSubject, Body: &enBody},
			},
		},
		GuestTip: &settingsmessaging.OrderEmailGuestTipPatch{ENUS: &guestTip},
	}

	got, err := service.PatchOrderEmailTemplateSetting(patch)
	if err != nil {
		t.Fatalf("patch setting: %v", err)
	}
	if got.Templates.PaidStockShortage.ZHCN.Subject != "已收到付款，正在人工处理" ||
		got.Templates.PaidStockShortage.ZHCN.Body != zhBody ||
		got.Templates.PaidStockShortage.ENUS.Subject != enSubject ||
		got.Templates.PaidStockShortage.ENUS.Body != enBody ||
		got.GuestTip.ENUS != guestTip {
		t.Fatalf("patched values mismatch: %#v", got)
	}
	if got.Templates.Paid.ZHCN != original.Templates.Paid.ZHCN ||
		got.Templates.Delivered.ENUS != original.Templates.Delivered.ENUS ||
		got.GuestTip.ZHCN != original.GuestTip.ZHCN {
		t.Fatalf("unrelated scenes were mutated: %#v", got)
	}

	reloaded, err := service.GetOrderEmailTemplateSetting()
	if err != nil {
		t.Fatalf("reload patched setting: %v", err)
	}
	if !reflect.DeepEqual(reloaded, got) {
		t.Fatalf("roundtrip mismatch\nwant: %#v\n got: %#v", got, reloaded)
	}
	persisted := repo.store[constants.SettingKeyOrderEmailTemplateConfig]
	if !reflect.DeepEqual(persisted, settingsmessaging.EncodeOrderEmailTemplateSetting(got)) {
		t.Fatalf("persisted map mismatch\nwant: %#v\n got: %#v", settingsmessaging.EncodeOrderEmailTemplateSetting(got), persisted)
	}
}

func TestOrderEmailTemplateSettingPatchRejectsInvalidAndLeavesStoredValue(t *testing.T) {
	repo := newMockSettingRepo()
	service := NewService(repo)
	valid := settingsmessaging.DefaultOrderEmailTemplateSetting()
	valid.Templates.PaidStockShortage.ZHCN.Subject = "保留的主题"
	valid.Templates.PaidStockShortage.ZHCN.Body = "保留的正文"
	encoded := settingsmessaging.EncodeOrderEmailTemplateSetting(valid)
	if _, err := repo.Upsert(constants.SettingKeyOrderEmailTemplateConfig, encoded); err != nil {
		t.Fatalf("seed valid setting: %v", err)
	}
	before := repo.store[constants.SettingKeyOrderEmailTemplateConfig]

	blankBody := "   "
	patch := settingsmessaging.OrderEmailTemplateSettingPatch{
		Templates: &settingsmessaging.OrderEmailTemplatesPatch{
			PaidStockShortage: &settingsmessaging.OrderEmailSceneTemplatePatch{
				ZHCN: &settingsmessaging.OrderEmailLocalizedTemplatePatch{Body: &blankBody},
			},
		},
	}

	_, err := service.PatchOrderEmailTemplateSetting(patch)
	if !errors.Is(err, settingsmessaging.ErrOrderEmailTemplateConfigInvalid) {
		t.Fatalf("patch error = %v, want %v", err, settingsmessaging.ErrOrderEmailTemplateConfigInvalid)
	}
	after := repo.store[constants.SettingKeyOrderEmailTemplateConfig]
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("invalid patch changed stored value\nbefore: %#v\nafter:  %#v", before, after)
	}
	reloaded, err := service.GetOrderEmailTemplateSetting()
	if err != nil {
		t.Fatalf("reload after invalid patch: %v", err)
	}
	if reloaded.Templates.PaidStockShortage.ZHCN.Subject != "保留的主题" ||
		reloaded.Templates.PaidStockShortage.ZHCN.Body != "保留的正文" {
		t.Fatalf("stored custom template was not preserved: %#v", reloaded.Templates.PaidStockShortage.ZHCN)
	}
}

func TestOrderEmailTemplateSettingPatchAndResetPropagateErrors(t *testing.T) {
	patchErr := errors.New("patch get failed")
	patchService := NewService(&failingSettingStore{getErr: patchErr})
	if _, err := patchService.PatchOrderEmailTemplateSetting(settingsmessaging.OrderEmailTemplateSettingPatch{}); !errors.Is(err, patchErr) {
		t.Fatalf("patch get error = %v, want %v", err, patchErr)
	}

	upsertErr := errors.New("setting upsert failed")
	repo := newMockSettingRepo()
	upsertService := NewService(&failingSettingStore{Store: repo, upsertErr: upsertErr})
	validPatch := settingsmessaging.OrderEmailTemplateSettingPatch{
		GuestTip: &settingsmessaging.OrderEmailGuestTipPatch{ENUS: stringPtrForTest("tip")},
	}
	if _, err := upsertService.PatchOrderEmailTemplateSetting(validPatch); !errors.Is(err, upsertErr) {
		t.Fatalf("patch upsert error = %v, want %v", err, upsertErr)
	}
	if len(repo.store) != 0 {
		t.Fatalf("failed upsert must not persist patch: %#v", repo.store)
	}
	if _, err := upsertService.ResetOrderEmailTemplateSetting(); !errors.Is(err, upsertErr) {
		t.Fatalf("reset upsert error = %v, want %v", err, upsertErr)
	}
}

func TestOrderEmailTemplateSettingResetPersistsDefaults(t *testing.T) {
	var nilService *Service
	wantDefault := settingsmessaging.DefaultOrderEmailTemplateSetting()
	if got, err := nilService.ResetOrderEmailTemplateSetting(); err != nil || !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("nil reset: setting=%#v err=%v", got, err)
	}

	repo := newMockSettingRepo()
	service := NewService(repo)
	custom := wantDefault
	custom.Templates.Paid.ENUS.Subject = "custom before reset"
	if _, err := repo.Upsert(constants.SettingKeyOrderEmailTemplateConfig, settingsmessaging.EncodeOrderEmailTemplateSetting(custom)); err != nil {
		t.Fatalf("seed custom setting: %v", err)
	}

	got, err := service.ResetOrderEmailTemplateSetting()
	if err != nil {
		t.Fatalf("reset setting: %v", err)
	}
	if !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("reset response mismatch\nwant: %#v\n got: %#v", wantDefault, got)
	}
	persisted := repo.store[constants.SettingKeyOrderEmailTemplateConfig]
	if !reflect.DeepEqual(persisted, settingsmessaging.EncodeOrderEmailTemplateSetting(wantDefault)) {
		t.Fatalf("reset persisted map mismatch\nwant: %#v\n got: %#v", settingsmessaging.EncodeOrderEmailTemplateSetting(wantDefault), persisted)
	}
	reloaded, err := service.GetOrderEmailTemplateSetting()
	if err != nil {
		t.Fatalf("reload reset setting: %v", err)
	}
	if !reflect.DeepEqual(reloaded, wantDefault) {
		t.Fatalf("reloaded reset mismatch\nwant: %#v\n got: %#v", wantDefault, reloaded)
	}
}

func stringPtrForTest(value string) *string {
	return &value
}
