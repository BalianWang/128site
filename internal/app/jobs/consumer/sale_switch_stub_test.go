package consumer

// saleSwitchOpen 是开售开关的测试替身：显式表示"开关已受权开启"。
type saleSwitchOpen struct{}

func (saleSwitchOpen) SaleEnabled() (bool, error) { return true, nil }
