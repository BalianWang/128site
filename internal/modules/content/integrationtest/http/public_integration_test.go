package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/dujiao-next/internal/constants"
	categorydomain "github.com/dujiao-next/internal/modules/catalog/category/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	contentapp "github.com/dujiao-next/internal/modules/content/application"
	contentdomain "github.com/dujiao-next/internal/modules/content/domain"
	"github.com/dujiao-next/internal/modules/content/infrastructure/gormstore"
	contenttransport "github.com/dujiao-next/internal/modules/content/transport/http"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupPublicContentHandlerTest(t *testing.T) (
	*contenttransport.PublicHandler,
	*contentapp.PostService,
	*contentapp.PostCategoryService,
	*contentapp.BannerService,
	*gorm.DB,
) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:public_content_handler_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&contentdomain.PostCategory{},
		&contentdomain.Post{},
		&contentdomain.PostProduct{},
		&contentdomain.Banner{},
	); err != nil {
		t.Fatalf("auto migrate public content tables: %v", err)
	}

	postStore := gormstore.NewPostStore(db)
	postService := contentapp.NewPostService(
		postStore,
		postStore,
		gormstore.NewPostCategoryStore(db),
		contentapp.SystemClock{},
	)
	postCategoryService := contentapp.NewPostCategoryService(gormstore.NewPostCategoryStore(db))
	bannerService := contentapp.NewBannerService(gormstore.NewBannerStore(db), contentapp.SystemClock{})
	return contenttransport.NewPublicHandler(postService, postCategoryService, bannerService),
		postService,
		postCategoryService,
		bannerService,
		db
}

func publicContentTestRouter(handler *contenttransport.PublicHandler) *gin.Engine {
	router := gin.New()
	public := router.Group("/api/v1/public")
	contenttransport.RegisterPublicRoutes(public, handler)
	return router
}

func requestPublicContent(t *testing.T, router http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for %s, got %d body=%s", path, recorder.Code, recorder.Body.String())
	}
	return recorder
}

func TestPublicContentHandlersReturnOnlyPublicData(t *testing.T) {
	handler, posts, categories, banners, _ := setupPublicContentHandlerTest(t)
	router := publicContentTestRouter(handler)

	published := true
	if _, err := posts.Create(context.Background(), contentapp.CreatePostInput{
		Slug:        "published-notice",
		Type:        constants.PostTypeNotice,
		TitleJSON:   map[string]interface{}{"zh-CN": "published"},
		IsPublished: &published,
	}); err != nil {
		t.Fatalf("create published notice: %v", err)
	}
	if _, err := posts.Create(context.Background(), contentapp.CreatePostInput{
		Slug:      "draft-notice",
		Type:      constants.PostTypeNotice,
		TitleJSON: map[string]interface{}{"zh-CN": "draft"},
	}); err != nil {
		t.Fatalf("create draft notice: %v", err)
	}

	activeCategory, err := categories.Create(context.Background(), contentapp.CreatePostCategoryInput{
		NameJSON: jsonmap.JSON{"zh-CN": "active"},
		Slug:     "active",
	})
	if err != nil {
		t.Fatalf("create active category: %v", err)
	}
	disabledCategory, err := categories.Create(context.Background(), contentapp.CreatePostCategoryInput{
		NameJSON: jsonmap.JSON{"zh-CN": "disabled"},
		Slug:     "disabled",
	})
	if err != nil {
		t.Fatalf("create disabled category: %v", err)
	}
	if _, err := categories.SetActive(context.Background(), disabledCategory.ID, false); err != nil {
		t.Fatalf("disable category: %v", err)
	}

	if _, err := banners.Create(context.Background(), contentapp.BannerInput{
		Name:     "public banner",
		Image:    "/uploads/banner.png",
		LinkType: constants.BannerLinkTypeNone,
	}); err != nil {
		t.Fatalf("create public banner: %v", err)
	}

	postsRecorder := requestPublicContent(t, router, "/api/v1/public/posts?type=notice")
	var postsResponse struct {
		StatusCode int `json:"status_code"`
		Data       []struct {
			Slug string `json:"slug"`
		} `json:"data"`
		Pagination response.Pagination `json:"pagination"`
	}
	if err := json.Unmarshal(postsRecorder.Body.Bytes(), &postsResponse); err != nil {
		t.Fatalf("decode posts response: %v body=%s", err, postsRecorder.Body.String())
	}
	if postsResponse.StatusCode != response.CodeOK || len(postsResponse.Data) != 1 || postsResponse.Data[0].Slug != "published-notice" {
		t.Fatalf("public list must hide drafts: %#v", postsResponse)
	}
	if postsResponse.Pagination.Total != 1 {
		t.Fatalf("public post pagination total want 1 got %#v", postsResponse.Pagination)
	}

	detailRecorder := requestPublicContent(t, router, "/api/v1/public/posts/published-notice")
	var detailResponse struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			Slug string `json:"slug"`
		} `json:"data"`
	}
	if err := json.Unmarshal(detailRecorder.Body.Bytes(), &detailResponse); err != nil {
		t.Fatalf("decode post detail response: %v", err)
	}
	if detailResponse.StatusCode != response.CodeOK || detailResponse.Data.Slug != "published-notice" {
		t.Fatalf("published detail mismatch: %#v", detailResponse)
	}

	draftRecorder := requestPublicContent(t, router, "/api/v1/public/posts/draft-notice")
	var draftResponse response.Response
	if err := json.Unmarshal(draftRecorder.Body.Bytes(), &draftResponse); err != nil {
		t.Fatalf("decode hidden draft response: %v", err)
	}
	if draftResponse.StatusCode != response.CodeNotFound {
		t.Fatalf("draft detail should be not found, got %#v", draftResponse)
	}

	categoriesRecorder := requestPublicContent(t, router, "/api/v1/public/post-categories")
	var categoriesResponse struct {
		StatusCode int `json:"status_code"`
		Data       []struct {
			ID       uint `json:"id"`
			ParentID uint `json:"parent_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(categoriesRecorder.Body.Bytes(), &categoriesResponse); err != nil {
		t.Fatalf("decode categories response: %v", err)
	}
	if categoriesResponse.StatusCode != response.CodeOK || len(categoriesResponse.Data) != 1 || categoriesResponse.Data[0].ID != activeCategory.ID || categoriesResponse.Data[0].ParentID != 0 {
		t.Fatalf("public categories must be active and flatten root parent: %#v", categoriesResponse)
	}

	bannersRecorder := requestPublicContent(t, router, "/api/v1/public/banners?limit=1")
	var bannersResponse struct {
		StatusCode int `json:"status_code"`
		Data       []struct {
			Image string `json:"image"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bannersRecorder.Body.Bytes(), &bannersResponse); err != nil {
		t.Fatalf("decode banners response: %v", err)
	}
	if bannersResponse.StatusCode != response.CodeOK || len(bannersResponse.Data) != 1 || bannersResponse.Data[0].Image != "/uploads/banner.png" {
		t.Fatalf("public banners response mismatch: %#v", bannersResponse)
	}
}

func TestPublicContentHandlersPreserveRepositoryErrorMapping(t *testing.T) {
	handler, _, _, _, db := setupPublicContentHandlerTest(t)
	router := publicContentTestRouter(handler)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("resolve sql database: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close sql database: %v", err)
	}

	for _, path := range []string{
		"/api/v1/public/posts",
		"/api/v1/public/banners",
	} {
		recorder := requestPublicContent(t, router, path)
		var got response.Response
		if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode error response for %s: %v", path, err)
		}
		if got.StatusCode != response.CodeInternal {
			t.Fatalf("expected internal error for %s, got %#v", path, got)
		}
	}

	recorder := requestPublicContent(t, router, "/api/v1/public/post-categories")
	var categories response.Response
	if err := json.Unmarshal(recorder.Body.Bytes(), &categories); err != nil {
		t.Fatalf("decode category error response: %v", err)
	}
	if categories.StatusCode != response.CodeInternal {
		t.Fatalf("category repository error should be observable as internal error, got %#v", categories)
	}
}

// 文章关联商品卡读取 products.price_amount 规范价：即使存在 0.01 的内部测试 SKU，
// 关联卡也只能展示真实档规范价，且响应中不得出现测试编码。
func TestPublicPostRelatedProductCardDoesNotLeakInternalTestSKU(t *testing.T) {
	handler, posts, _, _, db := setupPublicContentHandlerTest(t)
	if err := db.AutoMigrate(
		&categorydomain.Category{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
	); err != nil {
		t.Fatalf("migrate catalog tables: %v", err)
	}

	category := categorydomain.Category{
		Slug:     "content-card-category",
		NameJSON: jsonmap.JSON{"zh-CN": "content-card-category"},
		IsActive: true,
	}
	if err := db.Create(&category).Error; err != nil {
		t.Fatalf("create category: %v", err)
	}
	product := productdomain.Product{
		CategoryID:      category.ID,
		Slug:            "content-card-recharge",
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值商品"},
		PriceAmount:     money.FromDecimal(decimal.RequireFromString("199.00")),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	mockSKU := productdomain.ProductSKU{
		ProductID:   product.ID,
		SKUCode:     gptcontract.TestSKUCode,
		PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
		IsActive:    true,
	}
	if err := db.Create(&mockSKU).Error; err != nil {
		t.Fatalf("create mock sku: %v", err)
	}

	published := true
	post, err := posts.Create(context.Background(), contentapp.CreatePostInput{
		Slug:        "post-with-recharge-card",
		Type:        constants.PostTypeBlog,
		TitleJSON:   jsonmap.JSON{"zh-CN": "带商品卡的文章"},
		SummaryJSON: jsonmap.JSON{"zh-CN": "摘要"},
		ContentJSON: jsonmap.JSON{"zh-CN": "正文"},
		IsPublished: &published,
		ProductIDs:  &[]uint{product.ID},
	})
	if err != nil {
		t.Fatalf("create post with product link: %v", err)
	}

	router := publicContentTestRouter(handler)
	recorder := requestPublicContent(t, router, "/api/v1/public/posts/"+post.Slug)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	var raw map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode post detail: %v", err)
	}
	data, ok := raw["data"].(map[string]any)
	if !ok {
		t.Fatalf("missing data object: %v", raw)
	}
	related, ok := data["related_products"].([]any)
	if !ok || len(related) != 1 {
		t.Fatalf("expected one related product, got %#v", data["related_products"])
	}
	cardBytes, err := json.Marshal(related[0])
	if err != nil {
		t.Fatalf("marshal related card: %v", err)
	}
	cardJSON := string(cardBytes)
	if strings.Contains(cardJSON, gptcontract.TestSKUCode) || strings.Contains(cardJSON, "0.01") {
		t.Fatalf("related product card leaked internal test price/code: %s", cardJSON)
	}
	var card struct {
		ID          uint   `json:"id"`
		PriceAmount string `json:"price_amount"`
	}
	if err := json.Unmarshal(cardBytes, &card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	if card.ID != product.ID || !strings.Contains(card.PriceAmount, "199") {
		t.Fatalf("unexpected card id=%d price=%q (want product %d price ~199)", card.ID, card.PriceAmount, product.ID)
	}
}
