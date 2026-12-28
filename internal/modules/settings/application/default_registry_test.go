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

// failingSettingStore 仅用于让 GetByKey 返回仓储错误；其余方法由嵌入接口提供。
type failingSettingStore struct {
	settingscontract.Store
	getErr error
}

func (s *failingSettingStore) GetByKey(string) (jsonmap.JSON, bool, error) {
	return nil, false, s.getErr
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
