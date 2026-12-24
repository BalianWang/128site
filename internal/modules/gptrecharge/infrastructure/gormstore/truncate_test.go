package gormstore

import (
	"strings"
	"testing"
)

func TestDedupKeyForTruncatesAndPreservesUniqueness(t *testing.T) {
	short := "submit:1:2"
	if got := dedupKeyFor(short); got != short {
		t.Fatalf("short key must be unchanged, got %q", got)
	}

	// 200 字符公共前缀 + 不同后缀；裁剪后必须仍 ≤128 且不碰撞。
	longA := strings.Repeat("a", 190) + "-suffix-A"
	longB := strings.Repeat("a", 190) + "-suffix-B"
	keyA := dedupKeyFor(longA)
	keyB := dedupKeyFor(longB)
	if len(keyA) > columnWidthDedupKey {
		t.Fatalf("dedup key A length %d > %d", len(keyA), columnWidthDedupKey)
	}
	if len(keyB) > columnWidthDedupKey {
		t.Fatalf("dedup key B length %d > %d", len(keyB), columnWidthDedupKey)
	}
	if keyA == keyB {
		t.Fatalf("distinct long keys must not collide: %q vs %q", keyA, keyB)
	}
	if strings.HasSuffix(keyA, "-suffix-A") {
		t.Fatalf("suffix must be replaced by hash, not preserved: %q", keyA)
	}
}

func TestAuditReasonForTruncates(t *testing.T) {
	short := "reversal:TRADE-1"
	if got := auditReasonFor(short); got != short {
		t.Fatalf("short reason must be unchanged, got %q", got)
	}
	long := strings.Repeat("x", 200)
	if got := auditReasonFor(long); len(got) > columnWidthAuditReason {
		t.Fatalf("audit reason length %d > %d", len(got), columnWidthAuditReason)
	}
}
