package contract

import (
	"strings"
	"testing"
)

// TestUpstreamStatusToken 状态白名单：已知状态规范化保留，其余（含回显敏感文本）
// 一律收敛成 unrecognized，绝不返回原文（缺陷 N18）。
func TestUpstreamStatusToken(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "known_lower", input: "success", want: MerchantStatusSuccess},
		{name: "known_mixed_case", input: "  Pending_VERIFICATION ", want: MerchantStatusPendingVerification},
		{name: "known_failed", input: "failed", want: MerchantStatusFailed},
		{name: "unknown", input: "SECRET-STATUS-9f3a", want: UpstreamTokenUnrecognized},
		{name: "unknown_with_contact", input: "status buyer@example.com", want: UpstreamTokenUnrecognized},
		{name: "empty", input: "", want: UpstreamTokenUnrecognized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UpstreamStatusToken(tc.input)
			if got != tc.want {
				t.Fatalf("UpstreamStatusToken(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if strings.Contains(got, "SECRET") || strings.Contains(got, "buyer@example.com") {
				t.Fatalf("token must never echo the upstream value, got %q", got)
			}
		})
	}
}

// TestUpstreamEnumToken 通用枚举收敛：命中白名单（忽略大小写与首尾空白）返回规范值，
// 否则返回占位；空值同样返回占位。
func TestUpstreamEnumToken(t *testing.T) {
	allowed := []string{"card_key", "needs_attention"}
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "allowed", input: "Card_Key", want: "card_key"},
		{name: "allowed_padded", input: " needs_attention\t", want: "needs_attention"},
		{name: "not_allowed", input: "direct", want: UpstreamTokenUnrecognized},
		{name: "empty", input: "  ", want: UpstreamTokenUnrecognized},
		{name: "sensitive", input: "order 4111-1111", want: UpstreamTokenUnrecognized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := UpstreamEnumToken(tc.input, allowed, UpstreamTokenUnrecognized); got != tc.want {
				t.Fatalf("UpstreamEnumToken(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestUpstreamFailureReasonToken 失败原因只保留类别与不可逆指纹：空值是 unspecified；
// 原文不出现；同一原文同码、不同原文不同码（可聚类）；指纹定长 12 位。
func TestUpstreamFailureReasonToken(t *testing.T) {
	const sensitive = "card 4111-1111-1111-1111 owner buyer@example.com"

	first := UpstreamFailureReasonToken(sensitive)
	if !strings.HasPrefix(first, UpstreamTokenUnclassified+":") {
		t.Fatalf("failure reason token = %q, want %q prefix", first, UpstreamTokenUnclassified+":")
	}
	if len(first) != len(UpstreamTokenUnclassified)+1+12 {
		t.Fatalf("fingerprint must be fixed width 12, got %q", first)
	}
	for _, fragment := range []string{"4111", "buyer@example.com", "card ", "owner"} {
		if strings.Contains(first, fragment) {
			t.Fatalf("upstream fragment %q leaked into token %q", fragment, first)
		}
	}
	if empty := UpstreamFailureReasonToken("   "); empty != UpstreamTokenUnspecified {
		t.Fatalf("blank reason must be %q, got %q", UpstreamTokenUnspecified, empty)
	}
	if repeat := UpstreamFailureReasonToken(sensitive); repeat != first {
		t.Fatalf("same text must map to the same token: %q vs %q", first, repeat)
	}
	if other := UpstreamFailureReasonToken("quota exceeded"); other == first {
		t.Fatalf("different texts must not collide: %q", other)
	}
	if normalized := UpstreamFailureReasonToken("  Card 4111-1111-1111-1111 OWNER buyer@example.com "); normalized != first {
		t.Fatalf("case and padding must not change the token: %q vs %q", normalized, first)
	}
}
