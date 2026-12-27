package integrationtest

// saleSwitchOpen 是开售开关的测试替身：显式表示"开关已受权开启"。
// 开售授权在生产由 settings 行 + 受权端点承担；测试必须显式声明，不能靠缺省放行。
type saleSwitchOpen struct{}

func (saleSwitchOpen) SaleEnabled() (bool, error) { return true, nil }
