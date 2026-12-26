package container

import (
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"gorm.io/gorm"
)

// GptRechargeStoreKeys 是充值任务仓储的唯一密钥来源。
//
// 写路径（订单事务内 CreateTask，落联系方式密文与索引）与读路径（找回匹配、
// 后台受控解密、补偿任务）必须使用同一组密钥；两处各自取配置会随着装配顺序
// 漂移，导致密文能写不能读（缺陷 09）。因此容器只在这里读一次配置。
func (c *Container) GptRechargeStoreKeys() gptgormstore.Keys {
	cfg := c.Config.GptRecharge
	return gptgormstore.Keys{
		AESSecret:   cfg.AESSecret,
		IndexSecret: cfg.ContactIndexSecret,
	}
}

// RechargeTxStoreFactory 返回订单事务内使用的充值仓储工厂。
//
// 卡片以外的返回值为 nil 表示"未配置充值密钥"，调用方保持原有装配（仅测试场景）；
// 生产配置校验会保证启用充值时密钥必然存在。
func (c *Container) RechargeTxStoreFactory() func(*gorm.DB) gptcontract.Store {
	keys := c.GptRechargeStoreKeys()
	if !keys.Configured() {
		return nil
	}
	return func(tx *gorm.DB) gptcontract.Store {
		return gptgormstore.NewWithKeys(tx, keys)
	}
}
