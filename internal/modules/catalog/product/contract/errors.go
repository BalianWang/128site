package productcontract

import "errors"

// 商品查询、后台与写入用例共享的稳定错误 identity。
var (
	ErrNotFound                     = errors.New("not found")
	ErrSlugExists                   = errors.New("slug exists")
	ErrProductCategoryInvalid       = errors.New("product category invalid")
	ErrProductPriceInvalid          = errors.New("product price invalid")
	ErrProductPurchaseInvalid       = errors.New("product purchase invalid")
	ErrProductPurchaseLimitInvalid  = errors.New("product purchase limit invalid")
	ErrProductStockDisplayInvalid   = errors.New("product stock display invalid")
	ErrFulfillmentInvalid           = errors.New("fulfillment invalid")
	ErrManualStockInvalid           = errors.New("manual stock invalid")
	ErrProductSKUInvalid            = errors.New("product sku invalid")
	ErrProductAffiliateRateInvalid  = errors.New("product affiliate rate invalid")
	ErrProductSKUHasCardSecretStock = errors.New("product sku has card secret stock")
	ErrProductHasStock              = errors.New("product has stock")
	ErrProductHasOrderRecord        = errors.New("product has order record")
	ErrProductHasRechargeSecrets    = errors.New("product has recharge secrets")
	// ErrProductDeletePortMissing 表示级联删除事务缺少锁或库存计数端口：装配缺口必须
	// 拒绝删除，绝不能在"没加锁、没重算库存"的情况下照常级联（缺陷 N13）。
	ErrProductDeletePortMissing = errors.New("product delete transaction ports missing")
	// ErrProductRechargeBindingLocked 表示充值商品仍有内部库存或在途订单，禁止改绑商品用途或 SKU 绑定。
	ErrProductRechargeBindingLocked = errors.New("recharge product binding locked: stock or active orders exist")
	ErrResellerProductNotListed     = errors.New("reseller product not listed")
)
