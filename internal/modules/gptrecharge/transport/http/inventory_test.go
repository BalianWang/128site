package gpthttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/gin-gonic/gin"
)

type fakeInventoryReader struct {
	rows      []gptcontract.RechargeInventoryRow
	err       error
	productID uint
	calls     int
}

func (f *fakeInventoryReader) RechargeInventory(productID uint) ([]gptcontract.RechargeInventoryRow, error) {
	f.calls++
	f.productID = productID
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func inventoryRouter(handler *InventoryHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterAdminInventoryRoutes(router, handler)
	return router
}

func doInventoryRequest(router *gin.Engine, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// 缺少 product_id 或非法 product_id 一律 400，且不触达读端口（避免全表扫）。
func TestAdminRechargeInventoryRequiresProductID(t *testing.T) {
	reader := &fakeInventoryReader{}
	router := inventoryRouter(NewInventoryHandler(reader))

	for _, path := range []string{
		"/gpt-recharge/inventory",
		"/gpt-recharge/inventory?product_id=",
		"/gpt-recharge/inventory?product_id=abc",
		"/gpt-recharge/inventory?product_id=0",
	} {
		rec := doInventoryRequest(router, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s http status want 200 envelope got %d", path, rec.Code)
		}
		var body struct {
			StatusCode int    `json:"status_code"`
			Msg        string `json:"msg"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if body.StatusCode == 0 {
			t.Fatalf("%s must be rejected, got status_code=0 body=%s", path, rec.Body.String())
		}
	}
	if reader.calls != 0 {
		t.Fatalf("invalid product id must not reach reader, calls=%d", reader.calls)
	}
}

// 非充值商品（含不存在）统一 400，不泄露"是否存在"。
func TestAdminRechargeInventoryRejectsNonRechargeProduct(t *testing.T) {
	reader := &fakeInventoryReader{err: gptcontract.ErrInventoryProductInvalid}
	router := inventoryRouter(NewInventoryHandler(reader))

	rec := doInventoryRequest(router, "/gpt-recharge/inventory?product_id=42")
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.StatusCode == 0 {
		t.Fatalf("non recharge product must be rejected, body=%s", rec.Body.String())
	}
	if reader.productID != 42 {
		t.Fatalf("reader must receive product id 42, got %d", reader.productID)
	}
}

// 读端口内部错误按 500 返回，不把底层错误原文回显给后台页面。
func TestAdminRechargeInventoryHidesStoreError(t *testing.T) {
	reader := &fakeInventoryReader{err: errors.New("sql: connection refused secret-dsn")}
	router := inventoryRouter(NewInventoryHandler(reader))

	rec := doInventoryRequest(router, "/gpt-recharge/inventory?product_id=7")
	if strings.Contains(rec.Body.String(), "secret-dsn") {
		t.Fatalf("store error must not leak to response: %s", rec.Body.String())
	}
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.StatusCode == 0 {
		t.Fatalf("store error must fail closed, body=%s", rec.Body.String())
	}
}

// 正常返回四档计数与合计，响应体只有计数与 SKU 标识，没有任何码体字段。
func TestAdminRechargeInventoryAggregatesTotals(t *testing.T) {
	reader := &fakeInventoryReader{rows: []gptcontract.RechargeInventoryRow{
		{SKUID: 1, SKUCode: "PLUS", Available: 3, Reserved: 1, Used: 2, Quarantined: 1},
		{SKUID: 2, SKUCode: "PRO20", Available: 0, Reserved: 0, Used: 5},
	}}
	router := inventoryRouter(NewInventoryHandler(reader))

	rec := doInventoryRequest(router, "/gpt-recharge/inventory?product_id=9")
	var body struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			ProductID uint `json:"product_id"`
			Rows      []struct {
				SKUCode string `json:"sku_code"`
			} `json:"rows"`
			Totals struct {
				Available   int64 `json:"available"`
				Reserved    int64 `json:"reserved"`
				Used        int64 `json:"used"`
				Quarantined int64 `json:"quarantined"`
			} `json:"totals"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.StatusCode != 0 {
		t.Fatalf("want success got body=%s", rec.Body.String())
	}
	if body.Data.ProductID != 9 || len(body.Data.Rows) != 2 {
		t.Fatalf("unexpected payload %s", rec.Body.String())
	}
	if body.Data.Totals.Available != 3 || body.Data.Totals.Reserved != 1 ||
		body.Data.Totals.Used != 7 || body.Data.Totals.Quarantined != 1 {
		t.Fatalf("totals mismatch: %+v", body.Data.Totals)
	}
	// 只读汇总不得出现任何卡密内容字段。
	for _, forbidden := range []string{"card_key", "secret=", "card_secret\"", "fingerprint", "batch_no"} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatalf("inventory response must not contain %q: %s", forbidden, rec.Body.String())
		}
	}
}

// 未装配（reader 为 nil）时入口按停卖拒绝，而不是 panic 或返回空成功。
func TestAdminRechargeInventoryUnwiredFailsClosed(t *testing.T) {
	router := inventoryRouter(NewInventoryHandler(nil))

	rec := doInventoryRequest(router, "/gpt-recharge/inventory?product_id=1")
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.StatusCode == 0 {
		t.Fatalf("unwired inventory must fail closed, body=%s", rec.Body.String())
	}
}
