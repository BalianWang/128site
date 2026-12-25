package container

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/modules/content/infrastructure/gormstore"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/queue"

	adproxyapp "github.com/dujiao-next/internal/modules/adproxy/application"
	adproxygateway "github.com/dujiao-next/internal/modules/adproxy/infrastructure/adgateway"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cartapp "github.com/dujiao-next/internal/modules/cart/application"
	categoryapp "github.com/dujiao-next/internal/modules/catalog/category/application"
	contentapp "github.com/dujiao-next/internal/modules/content/application"
	couponapp "github.com/dujiao-next/internal/modules/coupon/application"
	couponproductadapter "github.com/dujiao-next/internal/modules/coupon/infrastructure/productadapter"
	fulfillmentapp "github.com/dujiao-next/internal/modules/fulfillment/application"
	fulfillmentqueue "github.com/dujiao-next/internal/modules/fulfillment/infrastructure/queueadapter"
	giftcardapp "github.com/dujiao-next/internal/modules/giftcard/application"
	giftcardsettingscurrency "github.com/dujiao-next/internal/modules/giftcard/infrastructure/settingscurrency"
	memberlevelapp "github.com/dujiao-next/internal/modules/memberlevel/application"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderrefund "github.com/dujiao-next/internal/modules/order/application/refund"
	orderqueue "github.com/dujiao-next/internal/modules/order/infrastructure/queueadapter"
	orderriskapp "github.com/dujiao-next/internal/modules/orderrisk/application"
	orderrisklimiter "github.com/dujiao-next/internal/modules/orderrisk/infrastructure/redislimiter"
	promotionapp "github.com/dujiao-next/internal/modules/promotion/application"
	sitemapapp "github.com/dujiao-next/internal/modules/sitemap/application"
	sitemapcontract "github.com/dujiao-next/internal/modules/sitemap/contract"
	sitemapcache "github.com/dujiao-next/internal/modules/sitemap/infrastructure/cacheadapter"
	sitemapcatalog "github.com/dujiao-next/internal/modules/sitemap/infrastructure/catalogreader"
	walletapp "github.com/dujiao-next/internal/modules/wallet/application"
	giftcardredeemgormuow "github.com/dujiao-next/internal/workflows/giftcardredeem/infrastructure/gormuow"
)

// walletRefundEmailQueue 将钱包退款邮件端口适配到异步任务队列。
type walletRefundEmailQueue struct {
	client *queue.Client
}

// EnqueueRechargeRefundEmail 为本次退款建立独立的通知任务。
func (q walletRefundEmailQueue) EnqueueRechargeRefundEmail(rechargeID, refundID uint, status string) error {
	return q.client.EnqueueWalletRechargeRefundEmail(queue.WalletRechargeRefundEmailPayload{RechargeID: rechargeID, RefundID: refundID, Status: status})
}

// initApplicationServices 装配内容、购物车、订单、履约和营销用例。
func (c *Container) initApplicationServices() {
	c.AdProxyService = adproxyapp.NewService(adproxygateway.New())
	postStore := gormstore.NewPostStore(gormdb.DB)
	postCategoryStore := gormstore.NewPostCategoryStore(gormdb.DB)
	c.ContentPostService = contentapp.NewPostService(
		postStore,
		postStore,
		postCategoryStore,
		contentapp.SystemClock{},
	)
	c.ContentPostCategoryService = contentapp.NewPostCategoryService(postCategoryStore)
	c.CategoryService = categoryapp.NewService(c.CategoryRepo)
	sitemapService, err := sitemapapp.NewService(
		sitemapcatalog.New(c.ProductRepo, c.CategoryRepo),
		sitemapcontract.PublishedPostReaderFunc(func(ctx context.Context, limit int) ([]sitemapcontract.PublishedPost, error) {
			posts, _, listErr := c.ContentPostService.ListPublic(ctx, contentapp.PublicPostQuery{
				Page:     1,
				PageSize: limit,
			})
			if listErr != nil {
				return nil, listErr
			}
			result := make([]sitemapcontract.PublishedPost, 0, len(posts))
			for _, post := range posts {
				result = append(result, sitemapcontract.PublishedPost{
					Slug:        post.Slug,
					CreatedAt:   post.CreatedAt,
					PublishedAt: post.PublishedAt,
				})
			}
			return result, nil
		}),
		sitemapcache.New(),
	)
	if err != nil {
		logger.Errorw("provider_init_sitemap_failed", "error", err)
		panic(err)
	}
	c.SitemapService = sitemapService
	c.CartService = cartapp.NewService(c.CartRepo, c.ProductRepo, c.ProductSKURepo, c.PromotionRepo, c.SettingService)
	c.WalletService = walletapp.NewService(walletapp.Options{
		Repository: c.WalletRepo, Transactions: c.WalletRepo, RefundConfig: c.SettingService,
		RefundEmails: walletRefundEmailQueue{client: c.QueueClient},
	})
	c.OrderRefundService = orderrefund.New(
		c.OrderStore,
		c.UserStore,
		c.AffiliateService,
		c.SettingService,
		c.WalletService,
		c.PaymentStore,
	)
	c.MemberLevelService = memberlevelapp.NewService(c.MemberLevelRepo, c.MemberLevelPriceRepo, c.MemberLevelUserRepo, c.UserProductPriceRepo)
	c.OrderRiskControlService = orderriskapp.NewService(orderriskapp.Options{
		Settings:    c.SettingService,
		RateLimiter: orderrisklimiter.New(),
	})
	orderQueue := orderqueue.New(c.QueueClient)
	rechargeProductID := c.rechargeProductIDAtStartup()
	c.OrderService = orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:              c.OrderStore,
		UserStore:               c.UserStore,
		ProductStore:            c.ProductRepo,
		ProductSKUStore:         c.ProductSKURepo,
		CouponStore:             c.CouponRepo,
		CouponUsageStore:        c.CouponUsageRepo,
		PromotionRepo:           c.PromotionRepo,
		Queue:                   orderQueue,
		SettingService:          c.SettingService,
		DefaultEmailConfig:      c.Config.Email,
		WalletService:           c.WalletService,
		AffiliateService:        c.AffiliateService,
		MemberLevelService:      c.MemberLevelService,
		ResellerPricingResolver: c.ResellerPricingResolver,
		ResellerAccounting:      c.ResellerAccountingLedger,
		RiskControlService:      c.OrderRiskControlService,
		RechargeProductID:       rechargeProductID,
		ExpireMinutes:           c.Config.Order.PaymentExpireMinutes,
	})
	c.FulfillmentService = fulfillmentapp.New(fulfillmentapp.Options{
		OrderStore:            c.OrderStore,
		FulfillmentStore:      c.FulfillmentStore,
		OrderQueue:            orderQueue,
		BotNotifier:           fulfillmentqueue.NewBotNotifier(c.QueueClient),
		SettingService:        c.SettingService,
		DefaultEmailConfig:    c.Config.Email,
		ExternalIdentityStore: c.ExternalIdentityStore,
	})
	// 内部卡密策略（缺陷 08）：加密密钥与指纹密钥独立于联系方式密钥，密钥缺失时
	// 不构造策略——导入内部卡一律拒绝，装配层据此拒绝开售，不静默存明文。
	c.CardSecretService = cardsecretapp.NewService(cardsecretapp.ServiceOptions{
		Secrets:        c.CardSecretRepo,
		Batches:        c.CardSecretBatchRepo,
		Transactions:   c.CardSecretRepo,
		Products:       c.ProductRepo,
		ProductSKUs:    c.ProductSKURepo,
		RechargePolicy: c.rechargeCardSecretPolicy(),
	})
	c.GiftCardService = giftcardapp.NewService(giftcardapp.Options{
		Repo:     c.GiftCardRepo,
		Users:    c.UserStore,
		Currency: giftcardsettingscurrency.New(c.SettingService),
		Redeemer: giftcardredeemgormuow.New(c.GiftCardRepo, c.WalletService),
	})
	c.CouponAdminService = couponapp.NewAdminService(c.CouponRepo).WithSKUDirectory(couponproductadapter.New(c.ProductSKURepo))
	c.PromotionAdminService = promotionapp.NewAdminService(c.PromotionRepo)
	c.ContentBannerService = contentapp.NewBannerService(
		gormstore.NewBannerStore(gormdb.DB),
		contentapp.SystemClock{},
	)
}

// CardSecretPolicy 暴露给装配层的内部卡密策略；未配置密钥时为 nil。
func (c *Container) CardSecretPolicy() *cardsecretrecharge.Policy {
	return c.rechargeCardSecretPolicy()
}

// rechargeCardSecretPolicy 由 gpt_recharge 的专用密钥构造内部卡密策略。
// 注入时机早于总开关生效（容器构造先于装配判定），因此只看密钥本身；密钥缺失或
// 与联系方式密钥同源时返回 nil，调用方必须按"不可用"处理，不得回落到明文。
func (c *Container) rechargeCardSecretPolicy() *cardsecretrecharge.Policy {
	if c == nil || c.Config == nil {
		return nil
	}
	if msg := c.Config.GptRecharge.ValidateCardSecretKeys(); msg != "" {
		logger.Errorw("provider_init_card_secret_policy_unavailable", "reason", msg)
		return nil
	}
	return cardsecretrecharge.NewPolicy(
		c.Config.GptRecharge.CardSecretKey,
		c.Config.GptRecharge.CardSecretFingerprintKey,
		c.Config.GptRecharge.CardSecretKeyVersion,
	)
}

// rechargeProductIDAtStartup 返回启动期注入的充值商品 ID。
//
// 商品下架、被改成其它交付类型或配置缺失时只降级为 0（下单入口
// CreateRechargeOrder 以 ErrRechargeProductNotConfigured fail-closed 拒绝新充值单），
// 绝不让整站启动失败——充值商品下架不应该连带普通商城无法启动（缺陷 14）。
// 存量订单的核对与售后由 gptrecharge 装配层按配置完整性独立判断，不依赖该 ID。
func (c *Container) rechargeProductIDAtStartup() uint {
	id, err := c.resolveRechargeProductID()
	if err != nil {
		logger.Errorw("provider_init_recharge_product_unavailable", "error", err)
		return 0
	}
	return id
}

// resolveRechargeProductID 把 gpt_recharge.product_id（字符串）解析为订单服务需要的
// 充值专用商品 ID，并校验商品存在、上架且交付类型为 gpt_recharge。
// 充值未启用时返回 0；任一校验失败返回错误，由调用方降级而不是拒绝启动。
func (c *Container) resolveRechargeProductID() (uint, error) {
	if !c.Config.GptRecharge.Enabled {
		return 0, nil
	}
	raw := strings.TrimSpace(c.Config.GptRecharge.ProductID)
	if raw == "" {
		return 0, errors.New("gpt recharge: product_id must not be empty when recharge is enabled")
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("gpt recharge: product_id %q is not a valid positive integer id", raw)
	}
	if c.ProductRepo == nil {
		return 0, errors.New("gpt recharge: product repository unavailable")
	}
	product, err := c.ProductRepo.GetByID(raw)
	if err != nil {
		return 0, fmt.Errorf("gpt recharge: recharge product lookup failed: %w", err)
	}
	if product == nil || !product.IsActive || product.FulfillmentType != constants.FulfillmentTypeGPTRecharge {
		return 0, fmt.Errorf("gpt recharge: product %q is not an active gpt_recharge product", raw)
	}
	return uint(id), nil
}
