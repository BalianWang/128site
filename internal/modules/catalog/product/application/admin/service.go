package productadmin

import productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"

// ProductRepository 是商品管理用例所需的最小商品端口。
type ProductRepository interface {
	GetByID(id string) (*productdomain.Product, error)
	GetAdminByID(id string) (*productdomain.Product, error)
	QuickUpdate(id string, fields map[string]interface{}) error
}

// CategoryRepository 是商品上架分类校验所需的最小分类端口。
type CategoryRepository interface {
	productdomain.CategoryAssignmentRepository
}

// CardSecretStockRepository 提供删除商品前的库存占用检查。
type CardSecretStockRepository interface {
	CountAvailable(productID, skuID uint) (int64, error)
	CountReserved(productID, skuID uint) (int64, error)
	// CountRechargeSecrets 统计未删除的充值内部卡数量；专用存在性检查，不计入普通库存。
	CountRechargeSecrets(productID uint) (int64, error)
}

// OrderHistoryRepository 提供删除商品前的成交记录检查。
type OrderHistoryRepository interface {
	CountOrderItemsByProduct(productID uint) (int64, error)
}

// ProductStockRepository 是删除事务内的库存计数端口：事务外检查只是快速失败，
// 删除前的最终裁决必须在锁定的事务里重算（缺陷 N13）。
type ProductStockRepository interface {
	CountAvailable(productID, skuID uint) (int64, error)
	CountReserved(productID, skuID uint) (int64, error)
	CountRechargeSecrets(productID uint) (int64, error)
}

// ProductSKULocker 按 product → SKU 顺序对商品行与 SKU 行加锁并重读，供商品级联删除
// 与内部卡首批入库 / 套餐改绑互相排除（缺陷 N13）。锁序与
// cardsecret gormstore.LockProductSKUs、product SKUStore.LockProductSKUs 完全一致。
type ProductSKULocker interface {
	LockProductSKUs(productID uint) (productdomain.Product, []productdomain.ProductSKU, error)
}

type ProductDeleteRepository interface {
	Delete(id string) error
}

type CardSecretDeleteRepository interface {
	DeleteByProduct(productID uint) error
}

type CardSecretBatchDeleteRepository interface {
	DeleteByProduct(productID uint) error
}

type SKUDeleteRepository interface {
	DeleteByProduct(productID uint) error
}

// MemberLevelPriceDeleteRepository 清理某商品的价格行；会员等级价与用户专属价共用。
type MemberLevelPriceDeleteRepository interface {
	DeleteByProduct(productID uint) error
}

type CartDeleteRepository interface {
	DeleteByProduct(productID uint) error
}

type ProductMappingDeleteRepository interface {
	DeleteByLocalProduct(productID uint) error
}

// DeleteRepositories 是一次商品级联删除事务中绑定的全部窄端口。
type DeleteRepositories struct {
	Products          ProductDeleteRepository
	CardSecrets       CardSecretDeleteRepository
	CardSecretBatches CardSecretBatchDeleteRepository
	SKUs              SKUDeleteRepository
	MemberLevelPrices MemberLevelPriceDeleteRepository
	UserPrices        MemberLevelPriceDeleteRepository
	Carts             CartDeleteRepository
	ProductMappings   ProductMappingDeleteRepository
	// StockLock / Stock 是删除事务内的最终裁决端口：缺失即视为装配缺口，
	// Delete 必须拒绝而不是跳过锁与库存重算（缺陷 N13）。
	StockLock ProductSKULocker
	Stock     ProductStockRepository
}

// UnitOfWork 隔离应用层与具体数据库事务实现。
type UnitOfWork interface {
	WithinTransaction(fn func(DeleteRepositories) error) error
}

type Options struct {
	Products     ProductRepository
	Categories   CategoryRepository
	CardSecrets  CardSecretStockRepository
	Orders       OrderHistoryRepository
	Transactions UnitOfWork
}

// AdminService 承载商品删除、快速更新和批发价管理用例。
type AdminService struct {
	products     ProductRepository
	categories   CategoryRepository
	cardSecrets  CardSecretStockRepository
	orders       OrderHistoryRepository
	transactions UnitOfWork
}

func NewAdminService(options Options) *AdminService {
	return &AdminService{
		products:     options.Products,
		categories:   options.Categories,
		cardSecrets:  options.CardSecrets,
		orders:       options.Orders,
		transactions: options.Transactions,
	}
}
