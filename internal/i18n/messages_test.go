package i18n

import "testing"

// TestRechargeSessionErrorKeysRegistered 断言会话提交 / 销毁 / 补交的五个业务错误键
// 在简中 / 繁中 / 英文三个 bundle 都已登记可读文案，用户端不会看到裸 key。
func TestRechargeSessionErrorKeysRegistered(t *testing.T) {
	keys := []string{
		"error.recharge_session_invalid",
		"error.recharge_session_not_found",
		"error.recharge_session_conflict",
		"error.recharge_session_not_attachable",
		"error.recharge_session_expired",
		"error.recharge_session_failed",
		"error.recharge_session_confirm_required",
		"error.recharge_contact_confirm_required",
		"error.card_secret_confirm_required",
		"error.recharge_session_already_erased",
		"error.recharge_account_active_subscription",
		"error.recharge_account_status_unknown",
		"error.recharge_account_check_unavailable",
	}
	locales := []string{LocaleZH, LocaleTW, LocaleEN}
	for _, locale := range locales {
		for _, key := range keys {
			msg := T(locale, key)
			if msg == "" {
				t.Errorf("%s/%s: 文案为空", locale, key)
			}
			if msg == key {
				t.Errorf("%s/%s: 未登记翻译，返回裸 key", locale, key)
			}
		}
	}
}
