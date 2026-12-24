package domain

import (
	"time"

	"github.com/dujiao-next/internal/constants"
)

// PurposeRecharge 标识充值专用内部卡密；普通卡目的为空字符串。
// 常量下沉到 domain，infrastructure 与 application 共用，避免基础设施反向依赖应用层。
const PurposeRecharge = constants.FulfillmentTypeGPTRecharge

const (
	StatusAvailable = "available"
	StatusReserved  = "reserved"
	StatusUsed      = "used"
)

// Secret 卡密库存实体。
type Secret struct {
	ID            uint       `gorm:"primarykey" json:"id"`                                                                           // 主键
	ProductID     uint       `gorm:"not null;index:idx_card_secret_reserve" json:"product_id"`                                       // 商品ID
	SKUID         uint       `gorm:"column:sku_id;not null;default:0;index:idx_card_secret_reserve" json:"sku_id"`                   // SKU ID
	BatchID       *uint      `gorm:"index" json:"batch_id,omitempty"`                                                                // 批次ID
	Secret        string     `gorm:"type:text;not null" json:"secret"`                                                               // 卡密内容（内部卡仅存认证密文）
	Status        string     `gorm:"not null;index:idx_card_secret_reserve" json:"status"`                                           // 状态（available/used）
	OrderID       *uint      `gorm:"index" json:"order_id,omitempty"`                                                                // 关联订单ID
	ReservedAt    *time.Time `gorm:"index" json:"reserved_at"`                                                                       // 占用时间
	UsedAt        *time.Time `gorm:"index" json:"used_at"`                                                                           // 使用时间
	Purpose       string     `gorm:"column:purpose;size:32;not null;default:'';index" json:"purpose"`                                // 用途：空字符串为普通卡，gpt_recharge 为充值内部卡
	Fingerprint   *string    `gorm:"column:fingerprint;size:64;uniqueIndex:uk_card_secret_fingerprint" json:"fingerprint,omitempty"` // 标准化码体的带密钥指纹，可空唯一，已用与软删仍占用唯一值
	KeyVersion    *string    `gorm:"column:key_version;size:16" json:"key_version,omitempty"`                                        // 加密密钥版本，内部卡必填
	QuarantinedAt *time.Time `gorm:"column:quarantined_at" json:"quarantined_at,omitempty"`                                          // 隔离时间；隔离不解除占用，分配查询一律排除
	CreatedAt     time.Time  `gorm:"index" json:"created_at"`                                                                        // 创建时间
	UpdatedAt     time.Time  `gorm:"index" json:"updated_at"`                                                                        // 更新时间
	DeletedAt     *time.Time `gorm:"index" json:"-"`                                                                                 // 软删除时间

	Batch *Batch `gorm:"foreignKey:BatchID" json:"batch,omitempty"` // 批次信息
}

// TableName 指定表名
func (Secret) TableName() string {
	return "card_secrets"
}
