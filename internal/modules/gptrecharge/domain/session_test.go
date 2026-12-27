package domain

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestSessionTableShape 校验表名、会话 TTL 与设计 §6.1 / 全局约束一致。
func TestSessionTableShape(t *testing.T) {
	if got := (Session{}).TableName(); got != "gpt_recharge_sessions" {
		t.Fatalf("table = %q", got)
	}
	if SessionTTL != 30*time.Minute {
		t.Fatalf("TTL = %v, want 30m", SessionTTL)
	}
}

// TestCanEraseSession 只有 attached/consumed/expired 可擦除；
// 已擦除与任何未知状态都返回 false，保证幂等擦除与状态机正确性。
func TestCanEraseSession(t *testing.T) {
	for _, state := range []SessionState{SessionAttached, SessionConsumed, SessionExpired} {
		if !CanEraseSession(state) {
			t.Fatalf("%s 应允许擦除", state)
		}
	}
	for _, state := range []SessionState{SessionErased, SessionState("bogus")} {
		if CanEraseSession(state) {
			t.Fatalf("%s 不应允许擦除", state)
		}
	}
}

// TestSessionStateConstants 状态字符串原值与设计 §6.1 状态表逐字对应。
func TestSessionStateConstants(t *testing.T) {
	want := map[SessionState]string{
		SessionAttached: "attached",
		SessionConsumed: "consumed",
		SessionExpired:  "expired",
		SessionErased:   "erased",
	}
	for state, val := range want {
		if string(state) != val {
			t.Fatalf("state constant = %q, want %q", string(state), val)
		}
	}
}

// TestEraseReasonConstants 七个擦除原因与设计 §7.4 取值集合逐字一致。
func TestEraseReasonConstants(t *testing.T) {
	want := []string{
		EraseReasonConsumed,
		EraseReasonExpired,
		EraseReasonBuyerDestroyed,
		EraseReasonOrderCancelled,
		EraseReasonRefunded,
		EraseReasonSuperseded,
		EraseReasonManualReview,
	}
	got := map[string]bool{}
	for _, r := range want {
		got[r] = true
	}
	expected := map[string]bool{
		"consumed":        true,
		"expired":         true,
		"buyer_destroyed": true,
		"order_cancelled": true,
		"refunded":        true,
		"superseded":      true,
		"manual_review":   true,
	}
	if len(got) != len(expected) {
		t.Fatalf("erase reason count = %d, want %d", len(got), len(expected))
	}
	for r := range expected {
		if !got[r] {
			t.Fatalf("缺少擦除原因 %q", r)
		}
	}
}

// TestSessionColumnsMatchSpec 会话字段与设计 §6.1 一一对应；
// payload_ciphertext 是唯一密文列，不得出现存放会话原文的明文列。
func TestSessionColumnsMatchSpec(t *testing.T) {
	wantFields := map[string]string{
		"ID":                "id",
		"TenantID":          "tenant_id",
		"RefDigest":         "ref_digest",
		"BrowserDigest":     "browser_digest",
		"PayloadCiphertext": "payload_ciphertext",
		"EmailIndex":        "email_index",
		"State":             "state",
		"OrderID":           "order_id",
		"ExpiresAt":         "expires_at",
		"ConsumedAt":        "consumed_at",
		"ErasedAt":          "erased_at",
		"EraseReason":       "erase_reason",
		"CreatedAt":         "created_at",
		"UpdatedAt":         "updated_at",
	}

	st := reflect.TypeOf(Session{})
	seen := make(map[string]bool, st.NumField())
	cipherFields := 0
	for i := 0; i < st.NumField(); i++ {
		field := st.Field(i)
		seen[field.Name] = true
		if strings.HasSuffix(field.Name, "Ciphertext") {
			cipherFields++
			if field.Name != "PayloadCiphertext" {
				t.Errorf("非预期密文字段 %s", field.Name)
			}
		}
		if strings.Contains(field.Name, "Token") || strings.Contains(field.Name, "AccessToken") {
			t.Errorf("禁止新增会话原文字段 %s", field.Name)
		}
	}
	for name, col := range wantFields {
		if !seen[name] {
			t.Errorf("缺少设计字段 %s (%s)", name, col)
		}
	}
	if cipherFields != 1 {
		t.Errorf("密文字段数 = %d, want 1 (PayloadCiphertext)", cipherFields)
	}
}
