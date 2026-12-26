package integrationtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dujiao-next/internal/app/container"
	httpserver "github.com/dujiao-next/internal/app/httpserver"
	"github.com/dujiao-next/internal/bootstrap/database/migrations"
	gptrechargebootstrap "github.com/dujiao-next/internal/bootstrap/gptrecharge"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/csrf"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// wireUpperAt 键名里出现大写字母即视为 PascalCase / 非 snake_case（snake_case 键全小写 + 下划线）。
var wireUpperAt = regexp.MustCompile(`[A-Z]`)

// wireCallRecord 记录一次真实 HTTP 交易的外层状态码与业务码，供收尾"整套无 5xx"断言。
type wireCallRecord struct {
	method     string
	path       string
	outer      int
	bizCode    int
	hasBizCode bool
}

// wireFixture 持有真实装配出的引擎，复用既有 TestRechargeCheckoutThroughRealContainer 已验证的装配方式。
type wireFixture struct {
	engine *gin.Engine
}

// wireSetup 装配真实容器：SQLite 内存库、种子充值商品/SKU/可用卡、离线队列与新鲜心跳协调器替身；
// OrderService / ReconcileService 仍是生产实现，未被 mock handler。
func wireSetup(t *testing.T) *wireFixture {
	t.Helper()
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, migrations.AutoMigrate())

	product := productdomain.Product{
		ID:              1001,
		Slug:            "gpt-recharge-plus",
		TitleJSON:       jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	require.NoError(t, gormdb.DB.Create(&product).Error)
	sku := productdomain.ProductSKU{
		ProductID:        1001,
		SKUCode:          "PLUS",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		CostPriceAmount:  money.FromDecimal(decimal.NewFromInt(50)),
		IsActive:         true,
		ManualStockTotal: constants.ManualStockUnlimited,
	}
	require.NoError(t, gormdb.DB.Create(&sku).Error)
	fp := "wire-fp-plus"
	keyVer := "v1"
	card := cardsecretdomain.Secret{
		ProductID:   1001,
		SKUID:       sku.ID,
		Secret:      "wire-sealed-plus-1",
		Status:      cardsecretdomain.StatusAvailable,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &fp,
		KeyVersion:  &keyVer,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	require.NoError(t, gormdb.DB.Create(&card).Error)

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.Web.AdminPath = "/admin"
	cfg.GptRecharge.Enabled = true
	cfg.GptRecharge.ProductID = "1001"
	cfg.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	cfg.GptRecharge.MerchantAPIKey = "test-merchant-key"
	cfg.GptRecharge.EpayVersion = "v1"
	// 收款资格（缺陷 N20）：真实装配链路要求一条启用的易支付渠道。
	cfg.GptRecharge.EpayChannelID = seedRechargeEpayChannel(t, "https://pay.example.com")
	cfg.GptRecharge.AESSecret = "integration-aes-secret-0123456789abcdef01234567"
	cfg.GptRecharge.ContactIndexSecret = "integration-index-secret-0123456789abcdef01"
	cfg.GptRecharge.RecoveryCodeSecret = "integration-recovery-secret-0123456789abcdef"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-49063"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-49063"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	c.PaymentProviderRegistry.Register(constants.PaymentProviderEpay, "", fakeRechargeVerifier{})
	require.NoError(t, gptrechargebootstrap.Assemble(c))

	fakeQueue := &enabledOfflineQueue{}
	c.OrderService = orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:         c.OrderStore,
		ProductStore:       c.ProductRepo,
		ProductSKUStore:    c.ProductSKURepo,
		Queue:              fakeQueue,
		SettingService:     c.SettingService,
		RiskControlService: c.OrderRiskControlService,
		RechargeProductID:  1001,
	})
	c.OrderService.SetRechargeCollectability(c.GptRechargeService)
	coord := &freshSaleCoordinator{alive: time.Now().UTC()}
	c.GptRechargeReconcile = gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:          c.GptRechargeStore,
		Coordinator:    coord,
		Alerts:         noopAlert{},
		AuthCapability: readyAuthContract{},
	})

	return &wireFixture{engine: httpserver.SetupRouter(c.Config, c)}
}

// wireSession 持有一个浏览器会话的安全 Cookie 与 CSRF 令牌。
type wireSession struct {
	cookie string
	csrf   string
}

// wireBrowser 走真实 POST /gpt-recharge/browser 建立会话。
func (f *wireFixture) wireBrowser(t *testing.T) wireSession {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil)
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "browser body=%s", rec.Body.String())

	var body struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotEmpty(t, body.Data.CSRFToken)

	var cookie string
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == "gpt_recharge_access" {
			cookie = ck.Value
		}
	}
	require.NotEmpty(t, cookie)
	return wireSession{cookie: cookie, csrf: body.Data.CSRFToken}
}

// wireDo 发一次真实请求：挂 Cookie / CSRF 头 / 幂等头，body 由调用方给定（nil 表示无 JSON 体）。
// 返回记录与解包后的 data（任意结构）。
func (f *wireFixture) wireDo(t *testing.T, recs *[]wireCallRecord, sess wireSession, method, path, body string, headers map[string]string) (wireCallRecord, map[string]interface{}) {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "/api/v1"+path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if sess.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: sess.cookie})
	}
	if sess.csrf != "" {
		req.Header.Set(csrf.TokenHeader, sess.csrf)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)

	var wrapped struct {
		StatusCode int                    `json:"status_code"`
		Data       map[string]interface{} `json:"data"`
	}
	hasBizCode := true
	if err := json.Unmarshal(rec.Body.Bytes(), &wrapped); err != nil {
		// 未注册路由 / 纯文本回包：无统一业务码，仅记录外层码。
		hasBizCode = false
		wrapped.StatusCode = -1
	}

	record := wireCallRecord{
		method: method, path: path, outer: rec.Code,
		bizCode: wrapped.StatusCode, hasBizCode: hasBizCode,
	}
	*recs = append(*recs, record)
	t.Logf("wire %s %s -> outer=%d biz=%d body=%s", method, path, rec.Code, wrapped.StatusCode, strings.TrimSpace(rec.Body.String()))
	return record, wrapped.Data
}

// wireCollectKeys 递归收集响应对象的全部键名（点号路径），供键名契约断言。
func wireCollectKeys(node interface{}, prefix string, out *[]string) {
	switch v := node.(type) {
	case map[string]interface{}:
		for k, child := range v {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			*out = append(*out, key)
			wireCollectKeys(child, key, out)
		}
	case []interface{}:
		for _, child := range v {
			wireCollectKeys(child, prefix, out)
		}
	}
}

// assertNoPascalCase 递归断言：无任何含大写字母的键，也无 digest / Digest 键。
func assertNoPascalCase(t *testing.T, node interface{}) {
	t.Helper()
	var keys []string
	wireCollectKeys(node, "", &keys)
	for _, k := range keys {
		leaf := k
		if idx := strings.LastIndex(k, "."); idx >= 0 {
			leaf = k[idx+1:]
		}
		require.False(t, wireUpperAt.MatchString(leaf), "键 %q 含大写字母（非 snake_case）: %s", leaf, k)
		require.NotEqual(t, "digest", strings.ToLower(leaf), "响应不得外泄 digest 键: %s", k)
	}
}

// TestRechargeWireThroughRealContainer 是"两侧单测全绿、真实 HTTP 一层就断"的端到端收口证据：
// 经真实 container.NewContainer + gptrechargebootstrap.Assemble 装配，走真实 SetupRouter 路由、
// CSRF 中间件与真实序列化，按前端真实发出的 body 形状与真实读取的字段名断言线上字节。
// 上游商户授权链路在本装配下不可用：涉及授权可达性的步骤断言明确 fail-closed 错误码，
// 不视为授权链路端到端通过。
func TestRechargeWireThroughRealContainer(t *testing.T) {
	f := wireSetup(t)
	var recs []wireCallRecord

	// 1) 建立持单浏览器会话（安全 Cookie + CSRF 令牌）。
	owner := f.wireBrowser(t)

	// 1b) 真实提交会话：新单按 1:1 绑定回执 session_ref。
	wireSessionRef := submitRechargeSession(t, f.engine, owner.cookie, owner.csrf)

	// 2) 真实下单：body 为前端真实形状 sku_id + contact，带 Idempotency-Key。
	skuID := seedWireSKUID(t)
	createBody := fmt.Sprintf(`{"sku_id":"%s","contact":"buyer@example.com","session_ref":%q}`,
		strconv.FormatUint(uint64(skuID), 10), wireSessionRef)
	createRec, orderData := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders",
		createBody, map[string]string{"Idempotency-Key": "rk-wire-1"})
	require.Equal(t, http.StatusOK, createRec.outer)
	require.Equal(t, 0, createRec.bizCode, "下单应成功: %s", createRec.path)

	orderNo, _ := orderData["order_no"].(string)
	require.NotEmpty(t, orderNo, "data.order_no 不得为空")
	require.False(t, strings.Trim(orderNo, "0123456789") == "", "订单号不得为纯数字: %s", orderNo)
	orderID, _ := orderData["order_id"].(float64)
	require.NotZero(t, orderID)

	// 3) 读取安全摘要：断言前端读取的键集合、allowed_actions 数组、expires_at 可解析或 null，
	//    且全响应无 PascalCase 键、无 digest 外泄。
	summaryRec, summaryData := f.wireDo(t, &recs, owner, http.MethodGet, "/gpt-recharge/orders/"+orderNo, "", nil)
	require.Equal(t, http.StatusOK, summaryRec.outer)
	require.Equal(t, 0, summaryRec.bizCode, "读取摘要应成功: %s", summaryRec.path)

	// 缺陷 25：摘要显式给出买家阶段与独立支付态，且不再出现父单原始 status 键。
	for _, want := range []string{"order_no", "sku_code", "amount", "currency", "stage", "payment_status", "expires_at", "allowed_actions"} {
		_, ok := summaryData[want]
		require.True(t, ok, "摘要响应缺少键 %q", want)
	}
	_, hasLegacyStatus := summaryData["status"]
	require.False(t, hasLegacyStatus, "摘要不得再暴露父单原始 status 键: %v", summaryData)
	require.Equal(t, "pending_payment", summaryData["stage"], "未付款单阶段必须是待付款: %v", summaryData)
	require.Equal(t, "unpaid", summaryData["payment_status"], "未付款单支付态必须是 unpaid: %v", summaryData)
	// 套餐编码必须取到真实值：专用下单把订单项挂在子单上，父单本身没有订单项，
	// 只按父单取会静默返回空串（详情页看不到所购套餐）。
	require.Equal(t, "PLUS", summaryData["sku_code"], "摘要 sku_code 必须回填真实套餐编码: %v", summaryData)
	_, isArray := summaryData["allowed_actions"].([]interface{})
	require.True(t, isArray, "allowed_actions 必须是数组")
	if expires, ok := summaryData["expires_at"]; ok && expires != nil {
		expiresStr, _ := expires.(string)
		if expiresStr != "" {
			_, err := time.Parse(time.RFC3339, expiresStr)
			require.NoError(t, err, "expires_at 须为可解析 RFC3339 时间或 null")
		}
	}
	assertNoPascalCase(t, summaryData)

	// 4) preview-grant：body 带空 ref。任务仍是待付态，服务层在访问权复核处 fail-closed；
	//    断言请求被正确解析到服务层（非形状绑定错误），且不是 500。
	previewRec, _ := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/preview-grant",
		`{"ref":""}`, nil)
	require.NotEqual(t, 500, previewRec.bizCode, "preview-grant 不得 500: %s", previewRec.path)
	require.Contains(t, []int{400, 403, 404}, previewRec.bizCode, "preview-grant 应为 4xx 拒绝: %s", previewRec.path)

	// 5) preview-grant 完全空体（不带任何 JSON）：须有确定错误码，不能 500。
	previewEmptyRec, _ := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/preview-grant", "", nil)
	require.NotEqual(t, 500, previewEmptyRec.bizCode, "空体 preview-grant 不得 500: %s", previewEmptyRec.path)

	// 6) confirm-grant：携带占位 challenge_id。待付态下 fail-closed，非 500。
	confirmRec, _ := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/confirm-grant",
		`{"challenge_id":"not-a-real-challenge"}`, nil)
	require.NotEqual(t, 500, confirmRec.bizCode, "confirm-grant 不得 500: %s", confirmRec.path)

	// 7) change-account：换一个未授权浏览器会话调用，断言 403 且任务行零副作用。
	stranger := f.wireBrowser(t)
	taskBefore := wireLoadTask(t, uint(orderID))
	changeRec, _ := f.wireDo(t, &recs, stranger, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/change-account", `{}`, nil)
	require.Equal(t, 403, changeRec.bizCode, "未授权换号应 403: %s", changeRec.path)
	taskAfter := wireLoadTask(t, uint(orderID))
	require.Equal(t, taskBefore.Version, taskAfter.Version, "未授权 Actor 不得改动任务 version")
	require.Equal(t, taskBefore.UpdatedAt.Unix(), taskAfter.UpdatedAt.Unix(), "未授权 Actor 不得改动任务 updated_at")
	// 越权路径必须在写任何东西之前就拒绝：挑战摘要、授权密文、提交代次、访问版本、
	// 状态与预留卡都不得变化（否则越权请求能清掉他人的挑战/授权并推进代次）。
	require.Equal(t, taskBefore.ChallengeDigest, taskAfter.ChallengeDigest, "未授权换号不得清/改挑战摘要")
	require.Equal(t, taskBefore.GrantRefCiphertext, taskAfter.GrantRefCiphertext, "未授权换号不得清/改授权密文")
	require.Equal(t, taskBefore.AttemptNo, taskAfter.AttemptNo, "未授权换号不得推进提交代次")
	require.Equal(t, taskBefore.AccessVersion, taskAfter.AccessVersion, "未授权换号不得改动访问版本")
	require.Equal(t, taskBefore.Status, taskAfter.Status, "未授权换号不得改动任务状态")
	cardsBefore := wireReservedCardStatuses(t, taskBefore.ChildOrderID)
	require.NotEmpty(t, cardsBefore, "夹具必须存在挂在子单上的预留卡，否则该断言无意义")
	require.Equal(t, cardsBefore, wireReservedCardStatuses(t, taskAfter.ChildOrderID), "未授权换号不得改动预留卡")

	// 8) 不存在的纯数字订单号：404/403，不泄露存在性。
	unknownRec, _ := f.wireDo(t, &recs, owner, http.MethodGet, "/gpt-recharge/orders/99999999999999", "", nil)
	require.Contains(t, []int{403, 404}, unknownRec.bizCode, "未知订单号应 404/403: %s", unknownRec.path)

	// 9) 把任务夹具推进到等待授权并补一条归属实收：签发找回码与一次性挑战不访问上游商户，
	//    此处用真实 HTTP 路径验证其成功响应的序列化字节。该推进是测试夹具，不代表真实收款链路通过。
	wirePromoteToAwaitingAuth(t, uint(orderID))

	recoveryRec, recoveryData := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/recovery-code", `{}`, nil)
	require.Equal(t, 0, recoveryRec.bizCode, "持单会话签发找回码应成功: %s", recoveryRec.path)
	recoveryCode, _ := recoveryData["recovery_code"].(string)
	require.NotEmpty(t, recoveryCode, "data.recovery_code 非空")

	challengeRec, challengeData := f.wireDo(t, &recs, owner, http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/challenge", `{}`, nil)
	require.Equal(t, 0, challengeRec.bizCode, "持单会话签发挑战应成功: %s", challengeRec.path)
	challengeID, _ := challengeData["challenge_id"].(string)
	require.NotEmpty(t, challengeID, "data.challenge_id 非空")
	assertNoPascalCase(t, challengeData)

	// 9.1) 阶段与支付态互相独立：夹具把任务推进到待授权（父单仍待付款），
	//      摘要必须报 stage=awaiting_auth 且 payment_status=unpaid——旧实现把父单状态
	//      直接当阶段下发，这里会退化成 status=pending_payment 而看不出真实进度（缺陷 25）。
	stageRec, stageData := f.wireDo(t, &recs, owner, http.MethodGet, "/gpt-recharge/orders/"+orderNo, "", nil)
	require.Equal(t, 0, stageRec.bizCode, "读取摘要应成功: %s", stageRec.path)
	require.Equal(t, "awaiting_auth", stageData["stage"], "阶段应跟随任务态: %v", stageData)
	require.Equal(t, "unpaid", stageData["payment_status"], "支付态不应被阶段污染: %v", stageData)

	// 10) 收尾：整套交易无 5xx（外层与业务码均不得为 500）。
	for _, r := range recs {
		require.NotEqual(t, http.StatusInternalServerError, r.outer, "外层不得 500: %s %s", r.method, r.path)
		if r.hasBizCode {
			require.NotEqual(t, 500, r.bizCode, "业务码不得 500: %s %s", r.method, r.path)
		}
	}
}

// seedWireSKUID 返回种子 SKU 的主键（夹具种子在 wireSetup 内创建）。
func seedWireSKUID(t *testing.T) uint {
	t.Helper()
	var sku productdomain.ProductSKU
	require.NoError(t, gormdb.DB.Where("product_id = ? AND sku_code = ?", 1001, "PLUS").First(&sku).Error)
	return sku.ID
}

// wireLoadTask 按父订单 ID 读取任务行，供零副作用断言。
func wireLoadTask(t *testing.T, parentOrderID uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	require.NoError(t, gormdb.DB.Where("parent_order_id = ?", parentOrderID).First(&task).Error)
	return task
}

// wirePromoteToAwaitingAuth 在夹具层把任务置为等待授权并补归属实收，使找回码 / 挑战两步可达。
func wirePromoteToAwaitingAuth(t *testing.T, parentOrderID uint) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, gormdb.DB.Model(&gptdomain.Task{}).Where("parent_order_id = ?", parentOrderID).
		Update("status", gptdomain.StatusAwaitingAuth).Error)

	receipt := gptdomain.Receipt{
		Provider:           constants.PaymentProviderEpay,
		MerchantAccount:    "M1001",
		ChannelTradeNo:     "T-WIRE-1",
		GatewayOrderNo:     "RGP-WIRE-1",
		OrderID:            &parentOrderID,
		FulfillmentOrderID: &parentOrderID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		EvidenceSource:     paymentcontract.EpayEvidenceSourceCallback,
		ProofKind:          paymentcontract.EpayProofCallbackMD5Signed,
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	require.NoError(t, gormdb.DB.Create(&receipt).Error)
}

// wireReservedCardStatuses 返回该子单名下预留卡的 "id:status" 列表，用于断言越权请求
// 未改动预留卡（既不核销也不释放）。
func wireReservedCardStatuses(t *testing.T, childOrderID uint) []string {
	t.Helper()
	var cards []cardsecretdomain.Secret
	require.NoError(t, gormdb.DB.Where("order_id = ?", childOrderID).Order("id").Find(&cards).Error)
	out := make([]string, 0, len(cards))
	for _, card := range cards {
		out = append(out, fmt.Sprintf("%d:%s", card.ID, card.Status))
	}
	return out
}
