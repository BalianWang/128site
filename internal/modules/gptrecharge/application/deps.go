package application

// requireNonNil 构造期非空断言：核心依赖缺失时直接 panic，使测试装配路径同样
// fail-closed，避免到运行时才暴露 nil 解引用。可选容错依赖（闸门、卡源、告警、
// 快照读取等）仍按既有运行时 nil 容忍口径处理，不在此断言。
func requireNonNil(dep any, name string) {
	if dep == nil {
		panic("gpt recharge: " + name + " is nil")
	}
}
