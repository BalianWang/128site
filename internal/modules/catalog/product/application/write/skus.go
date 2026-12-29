package productwrite

import (
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"

	"github.com/dujiao-next/internal/constants"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

// syncSingleProductSKU 把商品收敛为单规格模式：恰好保留一行 DEFAULT SKU，删除其余规格行。
//
// DEFAULT 行是单规格约定的内部表示（见 productdomain.DefaultSKUCode），后台不把它当作
// 一条"规格"展示，因此用户在界面上删除全部规格后保存，得到的就是这个状态。
//
// 删除会连带让被删 SKU 的卡密库存失去归属，因此复用多规格路径的库存守卫：
// 待删 SKU 只要还有可用或未核销的卡密库存，就拒绝而不是静默删除。
func (s *WriteService) syncSingleProductSKU(
	skuRepo SKURepository,
	cardSecretRepo CardSecretStockRepository,
	orderRepo RechargeOrderRepository,
	productID uint,
	fulfillmentType string,
	priceAmount decimal.Decimal,
	costPriceAmount decimal.Decimal,
	manualStockTotal *int,
) error {
	if skuRepo == nil || productID == 0 {
		return nil
	}
	if strings.TrimSpace(fulfillmentType) == constants.FulfillmentTypeGPTRecharge {
		// 充值商品必须保留显式套餐规格（PLUS/PRO5/PRO20/PRO50），禁止回落为单规格 DEFAULT 行。
		return productcontract.ErrProductSKUInvalid
	}
	skus, err := skuRepo.ListByProduct(productID, false)
	if err != nil {
		return err
	}
	if len(skus) == 0 {
		return skuRepo.Create(&productdomain.ProductSKU{
			ProductID:         productID,
			SKUCode:           productdomain.DefaultSKUCode,
			SpecValuesJSON:    jsonmap.JSON{},
			PriceAmount:       money.FromDecimal(priceAmount),
			CostPriceAmount:   money.FromDecimal(costPriceAmount),
			ManualStockTotal:  derefStock(manualStockTotal),
			ManualStockLocked: 0,
			ManualStockSold:   0,
			IsActive:          true,
			SortOrder:         0,
		})
	}
	targetIndex := pickSingleModeTargetSKUIndex(skus)
	if targetIndex < 0 || targetIndex >= len(skus) {
		return productcontract.ErrProductSKUInvalid
	}

	// 先确认待删除的行可以安全删除，避免删到一半才发现有卡密库存。
	for i := range skus {
		if i == targetIndex {
			continue
		}
		if err := ensureSKURemovable(cardSecretRepo, productID, fulfillmentType, skus[i]); err != nil {
			return err
		}
	}

	target := skus[targetIndex]
	target.PriceAmount = money.FromDecimal(priceAmount)
	target.CostPriceAmount = money.FromDecimal(costPriceAmount)
	// nil 表示本次未修改库存：保留 SKU 上被下单预占后的实时值
	if manualStockTotal != nil {
		target.ManualStockTotal = *manualStockTotal
	}
	target.IsActive = true
	target.SpecValuesJSON = jsonmap.JSON{}
	// 切回单规格后这行 SKU 在后台编辑框里是隐藏的（只有一行且编码为 DEFAULT），
	// 残留的返利比例既看不到也清不掉，却仍会被 ResolveAffiliateRate 优先采用。
	// 因此合并时清空，回到「跟随商品 / 全站」语义。
	target.AffiliateRatePercent = nil
	if strings.ToUpper(strings.TrimSpace(target.SKUCode)) != strings.ToUpper(productdomain.DefaultSKUCode) {
		// 改名为 DEFAULT 前先清理同编码的软删除残留，否则会撞唯一索引。
		if err := skuRepo.PurgeSoftDeletedByProductAndCode(productID, productdomain.DefaultSKUCode); err != nil {
			return err
		}
		target.SKUCode = productdomain.DefaultSKUCode
	}
	if err := skuRepo.Update(&target); err != nil {
		return err
	}

	for i := range skus {
		if i == targetIndex {
			continue
		}
		if err := skuRepo.Delete(skus[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// ensureSKURemovable 在自动发货场景下校验该 SKU 是否可以安全删除（无卡密库存占用）。
// 非自动发货或未注入卡密仓储时直接放行。
func ensureSKURemovable(cardSecretRepo CardSecretStockRepository, productID uint, fulfillmentType string, sku productdomain.ProductSKU) error {
	if cardSecretRepo == nil || productID == 0 || strings.TrimSpace(fulfillmentType) != constants.FulfillmentTypeAuto {
		return nil
	}
	total, available, used, err := cardSecretRepo.CountByProduct(productID, sku.ID)
	if err != nil {
		return err
	}
	if available > 0 || total-used > 0 {
		return productcontract.ErrProductSKUHasCardSecretStock
	}
	return nil
}

// pickSingleModeTargetSKUIndex 选择单规格模式下存续的那一行。
// 单规格模式的唯一存续行必须是 DEFAULT，因此优先复用已存在的 DEFAULT 行（无论当前是否启用），
// 避免每次保存都新建一行；只有确实没有 DEFAULT 行时才退化为挑一个现有行改名。
func pickSingleModeTargetSKUIndex(skus []productdomain.ProductSKU) int {
	if len(skus) == 0 {
		return -1
	}
	defaultCode := strings.ToUpper(strings.TrimSpace(productdomain.DefaultSKUCode))

	for i := range skus {
		if strings.ToUpper(strings.TrimSpace(skus[i].SKUCode)) == defaultCode {
			return i
		}
	}
	for i := range skus {
		if skus[i].IsActive {
			return i
		}
	}
	return 0
}

type normalizedProductSKU struct {
	ID               uint
	SKUCode          string
	SpecValuesJSON   jsonmap.JSON
	PriceAmount      money.Amount
	CostPriceAmount  money.Amount
	ManualStockTotal int
	KeepManualStock  bool // 未提交库存：落库时保留现有实时值
	// AffiliateRatePercent 为 SKU 级返利比例；nil 表示继承商品/全站比例。
	AffiliateRatePercent    *money.Amount
	AffiliateRatePercentSet bool // 请求是否携带该字段：未携带时保留 SKU 现有比例
	IsActive                bool
	SortOrder               int
}

// validateProductAffiliateRate 校验返利比例是否落在 0-100。
func validateProductAffiliateRate(rate *money.Amount) error {
	if rate == nil {
		return nil
	}
	if rate.LessThan(decimal.Zero) || rate.GreaterThan(decimal.NewFromInt(100)) {
		return productcontract.ErrProductAffiliateRateInvalid
	}
	return nil
}

func (s *WriteService) normalizeProductSKUInputs(inputs []ProductSKUInput, fulfillmentType string, existingSKUMap map[uint]productdomain.ProductSKU) ([]normalizedProductSKU, decimal.Decimal, int, bool, error) {
	if len(inputs) == 0 {
		return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
	}
	seenCode := make(map[string]struct{}, len(inputs))
	normalized := make([]normalizedProductSKU, 0, len(inputs))
	hasActive := false
	hasVisibleActive := false
	minActivePrice := decimal.Zero
	manualStockTotal := 0
	hasUnlimitedStock := false

	for _, input := range inputs {
		skuCode := strings.TrimSpace(input.SKUCode)
		if skuCode == "" {
			return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
		}
		if fulfillmentType == constants.FulfillmentTypeGPTRecharge {
			// 充值商品仅允许首发四个套餐编码；白名单只在充值商品内生效，普通商品编码不变。
			if _, ok := gptcontract.NormalizeSKUCode(skuCode); !ok {
				return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
			}
		}
		// 内部测试 SKU MOCK001 只能在“更新已存在的 gpt_recharge 商品”时由后台显式
		// 保留/新增；新建商品（existingSKUMap == nil）以及非充值商品一律拒绝。
		if gptcontract.IsInternalTestSKU(skuCode) &&
			(existingSKUMap == nil || fulfillmentType != constants.FulfillmentTypeGPTRecharge) {
			return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
		}
		codeKey := strings.ToLower(skuCode)
		if _, exists := seenCode[codeKey]; exists {
			return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
		}
		seenCode[codeKey] = struct{}{}

		priceAmount := input.PriceAmount.Round(2)
		if priceAmount.LessThanOrEqual(decimal.Zero) {
			return nil, decimal.Zero, 0, false, productcontract.ErrProductPriceInvalid
		}
		costPriceAmount := input.CostPriceAmount.Round(2)
		if costPriceAmount.LessThan(decimal.Zero) {
			return nil, decimal.Zero, 0, false, productcontract.ErrProductPriceInvalid
		}

		var existing productdomain.ProductSKU
		hasExisting := false
		if existingSKUMap != nil && input.ID > 0 {
			existing, hasExisting = existingSKUMap[input.ID]
			if !hasExisting {
				return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
			}
		}
		keepManualStock := input.ManualStockTotal == nil && fulfillmentType == constants.FulfillmentTypeManual
		manualTotal := 0
		if input.ManualStockTotal != nil {
			manualTotal = *input.ManualStockTotal
		} else if hasExisting {
			manualTotal = existing.ManualStockTotal
		}
		if manualTotal < constants.ManualStockUnlimited {
			return nil, decimal.Zero, 0, false, productcontract.ErrManualStockInvalid
		}
		if fulfillmentType != constants.FulfillmentTypeManual {
			manualTotal = 0
		}

		isActive := true
		if input.IsActive != nil {
			isActive = *input.IsActive
		}
		specValues := jsonmap.JSON{}
		if input.SpecValuesJSON != nil {
			specValues = jsonmap.JSON(input.SpecValuesJSON)
		}
		if err := validateProductAffiliateRate(input.AffiliateRatePercent); err != nil {
			return nil, decimal.Zero, 0, false, err
		}

		normalized = append(normalized, normalizedProductSKU{
			ID:                      input.ID,
			SKUCode:                 skuCode,
			SpecValuesJSON:          specValues,
			PriceAmount:             money.FromDecimal(priceAmount),
			CostPriceAmount:         money.FromDecimal(costPriceAmount),
			ManualStockTotal:        manualTotal,
			KeepManualStock:         keepManualStock,
			AffiliateRatePercent:    input.AffiliateRatePercent,
			AffiliateRatePercentSet: input.AffiliateRatePercentSet,
			IsActive:                isActive,
			SortOrder:               input.SortOrder,
		})

		if isActive {
			hasActive = true
		}
		// 规范价/库存聚合只统计公开可见的活跃真实 SKU；内部测试档 MOCK001 即使启用
		// 也不参与价格与库存聚合（其行仍按后台输入保留）。
		if isActive && gptcontract.IsPublicVisibleSKU(skuCode) {
			hasVisibleActive = true
			if minActivePrice.IsZero() || priceAmount.LessThan(minActivePrice) {
				minActivePrice = priceAmount
			}
			if fulfillmentType == constants.FulfillmentTypeManual {
				if manualTotal == constants.ManualStockUnlimited {
					hasUnlimitedStock = true
				} else {
					manualStockTotal += manualTotal
				}
			}
		}
	}

	if !hasActive {
		return nil, decimal.Zero, 0, false, productcontract.ErrProductSKUInvalid
	}
	if fulfillmentType != constants.FulfillmentTypeManual {
		manualStockTotal = 0
	} else if hasUnlimitedStock {
		manualStockTotal = constants.ManualStockUnlimited
	}
	return normalized, minActivePrice, manualStockTotal, hasVisibleActive, nil
}

// minActiveCostPrice 从已标准化的 SKU 列表中取最低公开可见活跃 SKU 的成本价
func minActiveCostPrice(skus []normalizedProductSKU) decimal.Decimal {
	first := true
	min := decimal.Zero
	for _, s := range skus {
		if !gptcontract.IsPublicVisibleActiveSKU(s.SKUCode, s.IsActive) {
			continue
		}
		d := s.CostPriceAmount.Decimal
		if first || d.LessThan(min) {
			min = d
			first = false
		}
	}
	return min
}

func (s *WriteService) applyProductSKUsWithStockGuard(
	skuRepo SKURepository,
	cardSecretRepo CardSecretStockRepository,
	orderRepo RechargeOrderRepository,
	productID uint,
	fulfillmentType string,
	rows []normalizedProductSKU,
) error {
	if skuRepo == nil || productID == 0 || len(rows) == 0 {
		return productcontract.ErrProductSKUInvalid
	}
	// 充值商品：先按 product → SKU 顺序加锁重读绑定，再统计内部库存与在途订单，与
	// 内部卡首批入库共用同一锁序（缺陷 27）。零库存窗口内并发首批入库必须先于本次改绑
	// 落库，改绑才能看到库存并拒绝；反过来本次改绑先落库，入库侧会读到新编码而拒绝。
	var existingRows []productdomain.ProductSKU
	if locker, ok := skuRepo.(rechargeBindingLocker); ok &&
		strings.TrimSpace(fulfillmentType) == constants.FulfillmentTypeGPTRecharge {
		_, locked, lockErr := locker.LockProductSKUs(productID)
		if lockErr != nil {
			return lockErr
		}
		existingRows = locked
	} else {
		listed, listErr := skuRepo.ListByProduct(productID, false)
		if listErr != nil {
			return listErr
		}
		existingRows = listed
	}
	existingByID := make(map[uint]productdomain.ProductSKU, len(existingRows))
	existingByCode := make(map[string]productdomain.ProductSKU, len(existingRows))
	for _, row := range existingRows {
		existingByID[row.ID] = row
		existingByCode[strings.ToLower(strings.TrimSpace(row.SKUCode))] = row
	}
	if err := s.ensureRechargeBindingSafe(orderRepo, cardSecretRepo, productID, fulfillmentType, existingRows, rows); err != nil {
		return err
	}
	if err := s.ensureAutoSKUCardSecretStockSafe(cardSecretRepo, productID, fulfillmentType, existingRows, rows, existingByID, existingByCode); err != nil {
		return err
	}

	kept := make(map[uint]struct{}, len(rows))
	for _, row := range rows {
		if row.ID > 0 {
			existing, ok := existingByID[row.ID]
			if !ok {
				return productcontract.ErrProductSKUInvalid
			}
			existing.SKUCode = row.SKUCode
			existing.SpecValuesJSON = row.SpecValuesJSON
			existing.PriceAmount = row.PriceAmount
			existing.CostPriceAmount = row.CostPriceAmount
			// 未携带返利比例时保留 SKU 现有值，避免旧页面提交时清空配置。
			if row.AffiliateRatePercentSet {
				existing.AffiliateRatePercent = row.AffiliateRatePercent
			}
			if !row.KeepManualStock {
				existing.ManualStockTotal = row.ManualStockTotal
			}
			existing.IsActive = row.IsActive
			existing.SortOrder = row.SortOrder
			if err := skuRepo.Update(&existing); err != nil {
				return err
			}
			kept[existing.ID] = struct{}{}
			existingByCode[strings.ToLower(strings.TrimSpace(existing.SKUCode))] = existing
			continue
		}

		codeKey := strings.ToLower(strings.TrimSpace(row.SKUCode))
		if existing, ok := existingByCode[codeKey]; ok {
			existing.SpecValuesJSON = row.SpecValuesJSON
			existing.PriceAmount = row.PriceAmount
			existing.CostPriceAmount = row.CostPriceAmount
			if row.AffiliateRatePercentSet {
				existing.AffiliateRatePercent = row.AffiliateRatePercent
			}
			if !row.KeepManualStock {
				existing.ManualStockTotal = row.ManualStockTotal
			}
			existing.IsActive = row.IsActive
			existing.SortOrder = row.SortOrder
			if err := skuRepo.Update(&existing); err != nil {
				return err
			}
			kept[existing.ID] = struct{}{}
			continue
		}

		// 清理同 sku_code 的软删除残留，避免唯一索引冲突
		if err := skuRepo.PurgeSoftDeletedByProductAndCode(productID, row.SKUCode); err != nil {
			return err
		}
		item := productdomain.ProductSKU{
			ProductID:            productID,
			SKUCode:              row.SKUCode,
			SpecValuesJSON:       row.SpecValuesJSON,
			PriceAmount:          row.PriceAmount,
			CostPriceAmount:      row.CostPriceAmount,
			ManualStockTotal:     row.ManualStockTotal,
			ManualStockLocked:    0,
			ManualStockSold:      0,
			AffiliateRatePercent: row.AffiliateRatePercent,
			IsActive:             row.IsActive,
			SortOrder:            row.SortOrder,
		}
		if err := skuRepo.Create(&item); err != nil {
			return err
		}
		kept[item.ID] = struct{}{}
	}

	for _, existing := range existingRows {
		if _, ok := kept[existing.ID]; ok {
			continue
		}
		if err := skuRepo.Delete(existing.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *WriteService) ensureAutoSKUCardSecretStockSafe(
	cardSecretRepo CardSecretStockRepository,
	productID uint,
	fulfillmentType string,
	existingRows []productdomain.ProductSKU,
	rows []normalizedProductSKU,
	existingByID map[uint]productdomain.ProductSKU,
	existingByCode map[string]productdomain.ProductSKU,
) error {
	if cardSecretRepo == nil || productID == 0 || strings.TrimSpace(fulfillmentType) != constants.FulfillmentTypeAuto {
		return nil
	}

	// nextActive 只收录本次保留的行；不在其中的行将被删除。
	nextActive := make(map[uint]bool, len(existingRows))
	for _, row := range rows {
		if row.ID > 0 {
			existing, ok := existingByID[row.ID]
			if !ok {
				return productcontract.ErrProductSKUInvalid
			}
			nextActive[existing.ID] = row.IsActive
			continue
		}

		codeKey := strings.ToLower(strings.TrimSpace(row.SKUCode))
		if existing, ok := existingByCode[codeKey]; ok {
			nextActive[existing.ID] = row.IsActive
		}
	}

	for _, existing := range existingRows {
		// 删除的行一律校验（与单规格收敛路径一致）；保留的行仅在由启用变为停用时校验。
		if active, kept := nextActive[existing.ID]; kept && (!existing.IsActive || active) {
			continue
		}
		if err := ensureSKURemovable(cardSecretRepo, productID, fulfillmentType, existing); err != nil {
			return err
		}
	}
	return nil
}

func derefStock(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// ensureRechargeTypeSwitchLocked 充值商品存在内部库存或在途订单时，禁止把商品用途切换出/切入充值类型。
func (s *WriteService) ensureRechargeTypeSwitchLocked(
	cardSecretRepo CardSecretStockRepository,
	orderRepo RechargeOrderRepository,
	productID uint,
) error {
	if cardSecretRepo == nil || productID == 0 {
		return nil
	}
	secrets, err := cardSecretRepo.CountRechargeSecrets(productID)
	if err != nil {
		return err
	}
	var activeOrders int64
	if orderRepo != nil {
		activeOrders, err = orderRepo.CountActiveOrderItemsByProduct(productID)
		if err != nil {
			return err
		}
	}
	if secrets == 0 && activeOrders == 0 {
		return nil
	}
	return productcontract.ErrProductRechargeBindingLocked
}

// ensureRechargeBindingSafe 充值商品存在内部库存或在途订单时，保护 SKU 与 CDK/订单之间的
// 绑定关系：既有行的 ID、归一化编码及相对顺序必须保持，删除、改名、调整既有行集合一律拒绝。
//
// 唯一例外是纯追加一条尚未存在的 MOCK001 内部测试行：必须恰好新增一行，且所有既有行仍按原
// 顺序保留。MOCK001 已存在时，它和真实档一样可以修改价格、成本、启用状态等非绑定展示/履约
// 属性；规格值、返利、库存等字段也沿用既有 Update 路径。商品级充值履约类型由
// ensureRechargeTypeSwitchLocked 单独保护。库存与在途订单均为空，或商品不是充值商品时放行。
func (s *WriteService) ensureRechargeBindingSafe(
	orderRepo RechargeOrderRepository,
	cardSecretRepo CardSecretStockRepository,
	productID uint,
	fulfillmentType string,
	existingRows []productdomain.ProductSKU,
	rows []normalizedProductSKU,
) error {
	if cardSecretRepo == nil || productID == 0 || strings.TrimSpace(fulfillmentType) != constants.FulfillmentTypeGPTRecharge {
		return nil
	}
	secrets, err := cardSecretRepo.CountRechargeSecrets(productID)
	if err != nil {
		return err
	}
	var activeOrders int64
	if orderRepo != nil {
		activeOrders, err = orderRepo.CountActiveOrderItemsByProduct(productID)
		if err != nil {
			return err
		}
	}
	if secrets == 0 && activeOrders == 0 {
		return nil
	}

	existingByID := make(map[uint]productdomain.ProductSKU, len(existingRows))
	existingByCode := make(map[string]productdomain.ProductSKU, len(existingRows))
	for _, row := range existingRows {
		existingByID[row.ID] = row
		existingByCode[strings.ToLower(strings.TrimSpace(row.SKUCode))] = row
	}
	kept := make(map[uint]struct{}, len(existingRows))
	matchedOrder := make([]uint, 0, len(existingRows))
	newRowCount := 0
	for _, row := range rows {
		normalizedCode := strings.ToLower(strings.TrimSpace(row.SKUCode))
		if row.ID > 0 {
			existing, ok := existingByID[row.ID]
			if !ok || !strings.EqualFold(existing.SKUCode, row.SKUCode) {
				return productcontract.ErrProductRechargeBindingLocked
			}
			kept[existing.ID] = struct{}{}
			matchedOrder = append(matchedOrder, existing.ID)
			continue
		}

		existing, ok := existingByCode[normalizedCode]
		if ok {
			kept[existing.ID] = struct{}{}
			matchedOrder = append(matchedOrder, existing.ID)
			continue
		}

		// 仅允许在已有真实/内部 SKU 之外纯追加一条 MOCK001。若请求同时包含其他新行、
		// 多条新行，或通过该入口新增非测试编码，仍按既有绑定锁拒绝。
		newRowCount++
		if newRowCount != 1 || len(rows) != len(existingRows)+1 ||
			!gptcontract.IsInternalTestSKU(row.SKUCode) {
			return productcontract.ErrProductRechargeBindingLocked
		}
	}

	if len(matchedOrder) != len(existingRows) {
		return productcontract.ErrProductRechargeBindingLocked
	}
	for index, existing := range existingRows {
		if matchedOrder[index] != existing.ID {
			return productcontract.ErrProductRechargeBindingLocked
		}
	}
	for _, existing := range existingRows {
		if _, ok := kept[existing.ID]; !ok {
			return productcontract.ErrProductRechargeBindingLocked
		}
	}
	return nil
}
