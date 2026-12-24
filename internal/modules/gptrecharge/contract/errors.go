package contract

import "errors"

// ErrSlotConflict 表示并发竞争下任务唯一索引（请求键/未付占位）冲突。
// 上层按占位冲突或幂等回放语义处理，不向调用方暴露底层数据库错误。
var ErrSlotConflict = errors.New("recharge task slot conflict")
