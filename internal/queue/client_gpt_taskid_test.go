package queue

// 缺陷 38 回归（队列侧）：充值任务的 asynq 任务 ID 必须每次投递唯一。
//
// Asynq 用 Redis 里 task key 的存在性判重；失败且不重试的任务只被搬去归档集合、
// key 仍然保留。所以"前缀:任务ID:代次"这种固定 ID 一旦被归档条目占住，同一代次的
// 后续补投会永远拿到 ID 冲突而进不了队列——任务再也领不到。

import (
	"strings"
	"testing"
)

func TestRechargeTaskIDIsUniquePerEnqueue(t *testing.T) {
	first := rechargeTaskID("gpt-submit", 42, 3)
	second := rechargeTaskID("gpt-submit", 42, 3)
	if first == second {
		t.Fatalf("same task generation must not reuse a task id: %q", first)
	}

	// 前缀与任务 / 代次保留，便于按代次检索归档与重试记录。
	for _, want := range []string{"gpt-submit:", ":42:3"} {
		if !strings.Contains(first, want) {
			t.Fatalf("task id %q must keep %q", first, want)
		}
	}
	if strings.ContainsAny(first, " \t\r\n") {
		t.Fatalf("task id must not contain whitespace, got %q", first)
	}

	// 不同代次 / 不同任务仍然可区分。
	if rechargeTaskID("gpt-query", 42, 3) == first {
		t.Fatalf("different prefix must yield different task id")
	}
	if rechargeTaskID("gpt-submit", 43, 3) == first {
		t.Fatalf("different task must yield different task id")
	}
	if rechargeTaskID("gpt-submit", 42, 4) == first {
		t.Fatalf("different attempt must yield different task id")
	}
}
