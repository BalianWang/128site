package container

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// rechargeWiringDBSeq 给每个夹具分配独立内存库名；用原子序号而非时间戳，
// 避免同纳秒并发取到同名库互相串数据。
var rechargeWiringDBSeq atomic.Uint64

func openRechargeWiringDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:recharge_wiring_%d?mode=memory&cache=shared", rechargeWiringDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&productdomain.Product{}, &productdomain.ProductSKU{}))
	return db
}

// TestRechargeProductUnavailableDegradesWithoutPanic 守住缺陷 14：充值商品下架或被改成
// 其它交付类型时，启动期只把注入的充值商品 ID 降级为 0（下单入口 fail-closed 拒绝），
// 绝不能让普通商城跟着无法启动。
func TestRechargeProductUnavailableDegradesWithoutPanic(t *testing.T) {
	db := openRechargeWiringDB(t)

	require.NoError(t, db.Create(&productdomain.Product{
		ID: 2001, Slug: "gpt-plus-off", TitleJSON: jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge, IsActive: false,
	}).Error)
	require.NoError(t, db.Create(&productdomain.Product{
		ID: 2002, Slug: "manual-now", TitleJSON: jsonmap.JSON{"zh": "Manual"},
		FulfillmentType: "manual", IsActive: true,
	}).Error)

	newContainer := func(enabled bool, pid string) *Container {
		cfg := &config.Config{}
		cfg.GptRecharge.Enabled = enabled
		cfg.GptRecharge.ProductID = pid
		return &Container{Config: cfg, ProductRepo: productgormstore.NewProductStore(db)}
	}

	// 未上架 / 交付类型不符 / 不存在 / 未启用：都返回 0，且不 panic。
	for _, tc := range []struct {
		name    string
		enabled bool
		pid     string
	}{
		{name: "下架商品", enabled: true, pid: "2001"},
		{name: "交付类型不符", enabled: true, pid: "2002"},
		{name: "商品不存在", enabled: true, pid: "9999"},
		{name: "总开关关闭", enabled: false, pid: "2001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				require.Equal(t, uint(0), newContainer(tc.enabled, tc.pid).rechargeProductIDAtStartup())
			})
		})
	}
}

func TestResolveRechargeProductID(t *testing.T) {
	db := openRechargeWiringDB(t)

	// 有效充值商品：1001（gpt_recharge、上架）；1002 为手工交付商品，必须被拒绝。
	require.NoError(t, db.Create(&productdomain.Product{
		ID: 1001, Slug: "gpt-plus", TitleJSON: jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge, IsActive: true,
	}).Error)
	require.NoError(t, db.Create(&productdomain.Product{
		ID: 1002, Slug: "manual", TitleJSON: jsonmap.JSON{"zh": "Manual"},
		FulfillmentType: "manual", IsActive: true,
	}).Error)

	newContainer := func(enabled bool, pid string) *Container {
		cfg := &config.Config{}
		cfg.GptRecharge.Enabled = enabled
		cfg.GptRecharge.ProductID = pid
		return &Container{Config: cfg, ProductRepo: productgormstore.NewProductStore(db)}
	}

	// 未启用：不注入，返回 0。
	id, err := newContainer(false, "").resolveRechargeProductID()
	require.NoError(t, err)
	require.Equal(t, uint(0), id)

	// 启用且商品有效：解析为 uint 注入。
	id, err = newContainer(true, "1001").resolveRechargeProductID()
	require.NoError(t, err)
	require.Equal(t, uint(1001), id)

	// 启动期校验失败一律拒绝：空值 / 不可解析 / 商品不存在 / 非 gpt_recharge 商品。
	for _, pid := range []string{"", "abc", "9999", "1002"} {
		_, err := newContainer(true, pid).resolveRechargeProductID()
		require.Error(t, err, "product_id %q must be rejected at startup", pid)
	}
}
