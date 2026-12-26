package contract

import (
	"errors"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
)

// ErrProtectedRechargeSecret 表示操作目标包含充值内部卡密；普通路径整批拒绝，
// 不做部分写入。
var ErrProtectedRechargeSecret = errors.New("recharge secret is protected")

// ErrDuplicateFingerprint 表示录入的内部卡指纹与既有卡（含已用、软删行）重复。
var ErrDuplicateFingerprint = errors.New("recharge fingerprint duplicate")

// ErrRechargeHoldNotFound 表示核销/释放没有匹配到本单预留的内部卡（卡已核销、
// 已被其他路径释放，或本就不持有）。调用方据此区分"正常竞争落空"与真实故障。
var ErrRechargeHoldNotFound = errors.New("recharge hold not found")

// Repository 持久化卡密库存并提供订单占用所需的原子状态迁移。
type Repository interface {
	CreateBatch(items []cardsecretdomain.Secret) error
	List(filter ListFilter) ([]cardsecretdomain.Secret, int64, error)
	ListIDs(filter ListFilter) ([]uint, error)
	ListByIDs(ids []uint) ([]cardsecretdomain.Secret, error)
	ListIDsByBatchID(batchID uint) ([]uint, error)
	CountByBatchIDs(batchIDs []uint) ([]BatchStatusCount, error)
	ListByOrderAndStatus(orderID uint, status string) ([]cardsecretdomain.Secret, error)
	ListAvailableByProduct(productID, skuID uint, limit int) ([]cardsecretdomain.Secret, error)
	ListAvailableByProductForUpdate(productID, skuID uint, limit int) ([]cardsecretdomain.Secret, error)
	ListAvailableByProductBatchForUpdate(productID, skuID, batchID uint, limit int) ([]cardsecretdomain.Secret, error)
	GetByID(id uint) (*cardsecretdomain.Secret, error)
	Update(secret *cardsecretdomain.Secret) error
	BatchUpdateStatus(ids []uint, status string, updatedAt time.Time) (int64, error)
	BatchDeleteByIDs(ids []uint) (int64, error)
	CountByProduct(productID, skuID uint) (int64, int64, int64, error)
	// CountRechargeSecrets 统计商品下未删除的充值内部卡数量；普通卡用途为空，不计入普通库存。
	CountRechargeSecrets(productID uint) (int64, error)
	CountAvailable(productID, skuID uint) (int64, error)
	CountAvailableByProductIDs(productIDs []uint) (map[uint]int64, error)
	CountReserved(productID, skuID uint) (int64, error)
	CountStockByProductIDs(productIDs []uint) ([]SKUStockCount, error)
	Reserve(ids []uint, orderID uint, reservedAt time.Time) (int64, error)
	ReleaseByOrder(orderID uint) (int64, error)
	MarkUsed(ids []uint, orderID uint, usedAt time.Time) (int64, error)
	DeleteByProduct(productID uint) error
}

// BatchRepository 持久化卡密导入批次。
type BatchRepository interface {
	Create(batch *cardsecretdomain.Batch) error
	GetByID(id uint) (*cardsecretdomain.Batch, error)
	ListByProduct(productID, skuID uint, page, pageSize int) ([]cardsecretdomain.Batch, int64, error)
	DeleteByProduct(productID uint) error
}

// UnitOfWork 在同一事务中暴露库存与批次端口。
type UnitOfWork interface {
	Transaction(fn func(secrets Repository, batches BatchRepository) error) error
}

type ProductRepository interface {
	GetByID(id string) (*productdomain.Product, error)
}

type ProductSKURepository interface {
	ListByProduct(productID uint, includeInactive bool) ([]productdomain.ProductSKU, error)
	GetByID(id uint) (*productdomain.ProductSKU, error)
	GetByProductAndCode(productID uint, skuCode string) (*productdomain.ProductSKU, error)
}

// SKUBindingLocker 由事务句柄实现：按 product → SKU 顺序对商品行与其 SKU 行加行锁并
// 重读绑定，供内部卡首批入库与充值套餐改绑互相排除（缺陷 27）。锁序必须与商品侧
// write.rechargeBindingLocker / gormstore.SKUStore.LockProductSKUs 完全一致，两侧不得
// 单独改动；未实现该口的实现（测试替身、无行锁后端）退化为普通读，调用方仍会在
// 事务内按重读结果校验前缀，保证不把旧 SKU 对象复用进写库。
type SKUBindingLocker interface {
	LockProductSKUs(productID uint) (productdomain.Product, []productdomain.ProductSKU, error)
}

// RechargeRepository 充值专用卡密操作端口。独立于普通 Repository，
// 既有普通接口与测试替身不扩容；实现绑定调用方事务句柄。
type RechargeRepository interface {
	// ReserveRecharge 按同 SKU 可用内部卡 FIFO（id asc）预留首张给子单，
	// 返回卡 ID；无可用卡或并发竞争失败时返回 0。
	ReserveRecharge(skuID, childID uint, now time.Time) (uint, error)
	// FinishRecharge 核销或安全释放本单预留卡；仅匹配用途、SKU、卡 ID、
	// reserved 状态与持有子单，恰好更新一行，否则回滚并返回错误。
	FinishRecharge(cardID, skuID, childID uint, consume bool, now time.Time) error
	// ListReservedByChildOrderID 列出持有该子单的**完整**预留关系（含已隔离卡）：
	// 关单与退款要靠它判断"这张子单到底占了几张卡"，隔离卡被隐藏会让关单因零张卡
	// 回滚、退款按无占卡处理，或在"隔离 + 正常"时把两张误判成唯一一张（缺陷 N14）。
	ListReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error)
	// ListReleasableReservedByChildOrderID 只列出**可外发**的预留卡（排除隔离卡）：
	// 发卡与交付读卡必须用这个视角，隔离卡一律不得分配（缺陷 08 语义）。
	ListReleasableReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error)
	// QuarantineReserved 把本子单预留卡标记为风险隔离：不回池、不核销、不可分配。
	// 只匹配用途、卡 ID、持有子单与 reserved 状态；隔离不解除既有占用关系。
	QuarantineReserved(cardID, childID uint, now time.Time) error
}

// RechargeStockCount 是按 SKU、状态与隔离标记统计的内部卡数量；只有计数，
// 不含码体、指纹或任何卡片内容，供后台"只读安全汇总"入口使用（缺陷 29）。
type RechargeStockCount struct {
	SKUID       uint
	Status      string
	Quarantined bool
	Total       int64
}

// RechargeStockReader 只读汇总内部充值卡库存。独立于普通 Repository，
// 既有普通接口与测试替身不扩容；未实现该口的后端只影响汇总入口。
type RechargeStockReader interface {
	// CountRechargeBySKU 按 SKU / 状态 / 隔离标记分组统计该商品的内部卡张数，
	// 只统计 purpose 为充值用途且未软删的行；普通卡一律不计入。
	CountRechargeBySKU(productID uint) ([]RechargeStockCount, error)
}
