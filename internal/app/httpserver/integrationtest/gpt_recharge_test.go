package integrationtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/app/container"
	httpserver "github.com/dujiao-next/internal/app/httpserver"
	"github.com/dujiao-next/internal/app/httpserver/middleware"
	"github.com/dujiao-next/internal/authz"
	"github.com/dujiao-next/internal/bootstrap/database/migrations"
	gptrechargebootstrap "github.com/dujiao-next/internal/bootstrap/gptrecharge"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	complianceapp "github.com/dujiao-next/internal/modules/compliance/application"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptmerchant "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/merchant"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	admindomain "github.com/dujiao-next/internal/modules/identity/admin/domain"
	adminstore "github.com/dujiao-next/internal/modules/identity/admin/infrastructure/gormstore"
	adminauthapp "github.com/dujiao-next/internal/modules/identity/adminauth/application"
	"github.com/dujiao-next/internal/modules/identity/jwttoken"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	gptrechargeapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/epay"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/rechargecreator"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/csrf"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// rechargeAdminCase 一条后台授权矩阵用例：method/path 与放行角色。
type rechargeAdminCase struct {
	method  string
	path    string
	allowed []string
}

func rechargeAdminCases() []rechargeAdminCase {
	return []rechargeAdminCase{
		{method: http.MethodGet, path: "/admin/gpt-recharge/orders", allowed: []string{"support", "integration", "finance"}},
		{method: http.MethodGet, path: "/admin/gpt-recharge/orders/1", allowed: []string{"support", "integration", "finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/orders/1/contact", allowed: []string{"support"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/orders/1/query", allowed: []string{"integration"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/orders/1/review", allowed: []string{"integration"}},
		{method: http.MethodGet, path: "/admin/gpt-recharge/receipts", allowed: []string{"finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/receipts/1/begin-refund", allowed: []string{"finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/receipts/1/confirm-refund", allowed: []string{"finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/receipts/1/reversal", allowed: []string{"finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/receipts/1/resolve-unpaid-refund", allowed: []string{"finance"}},
		{method: http.MethodGet, path: "/admin/gpt-recharge/breaker", allowed: []string{"support", "integration", "finance"}},
		{method: http.MethodPost, path: "/admin/gpt-recharge/breaker/recover", allowed: []string{"integration"}},
	}
}

// fakeRechargeVerifier 在集成测试里满足装配期验款能力断言；不产生真实外呼。
type fakeRechargeVerifier struct{}

func (fakeRechargeVerifier) Type() string { return constants.PaymentProviderEpay }

func (fakeRechargeVerifier) ValidateConfig(jsonmap.JSON, string) error { return nil }

func (fakeRechargeVerifier) CreatePayment(context.Context, jsonmap.JSON, paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	return nil, nil
}

func (fakeRechargeVerifier) VerifyRecharge(jsonmap.JSON, map[string][]string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

func (fakeRechargeVerifier) QueryRecharge(context.Context, jsonmap.JSON, string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

var _ paymentcontract.EpayRechargeVerifier = fakeRechargeVerifier{}

func setupRechargeContainer(t *testing.T) *container.Container {
	return setupRechargeContainerCompliance(t, true)
}

// setupRechargeContainerCompliance 装配充值测试容器；acknowledgeCompliance 控制是否
// 已确认支付合规声明。财务写端点挂在 PaymentComplianceRequired 闸后，未确认时返回 403。
func setupRechargeContainerCompliance(t *testing.T, acknowledgeCompliance bool) *container.Container {
	t.Helper()
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, migrations.AutoMigrate())

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.Web.AdminPath = "/admin"
	// 内部卡密密钥必须在容器构造前就位：CardSecretService 在 initServices 时按配置
	// 构造卡密策略，晚于构造再改配置不会回溯（生产同理，配置在启动前完整加载）。
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-30356"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-30356"
	// 联系方式加密/索引密钥同理必须在容器构造前就位：订单存储在 initRepositories 时
	// 就绑定充值事务仓储工厂，晚于构造再改配置会让事务内写侧退回访客凭据密钥（缺陷 09）。
	cfg.GptRecharge.AESSecret = "integration-aes-secret-0123456789abcdef01234567"
	cfg.GptRecharge.ContactIndexSecret = "integration-index-secret-0123456789abcdef01"
	cfg.GptRecharge.RecoveryCodeSecret = "integration-recovery-secret-0123456789abcdef"
	c, err := container.NewContainer(cfg)
	require.NoError(t, err)

	// 启用充值装配并注入测试验款器，使后台路由经真实 SetupRouter 注册；
	// 下游处理器在停装态返回业务错误，断言口径为非 401/403 即视为 RBAC 放行。
	c.Config.GptRecharge.Enabled = true
	c.Config.GptRecharge.ProductID = "1001"
	c.Config.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	c.Config.GptRecharge.MerchantAPIKey = "test-merchant-key"
	c.Config.GptRecharge.EpayVersion = "v1"
	c.PaymentProviderRegistry.Register(constants.PaymentProviderEpay, "", fakeRechargeVerifier{})
	require.NoError(t, gptrechargebootstrap.Assemble(c))

	if acknowledgeCompliance {
		require.NoError(t, c.ComplianceService.Acknowledge(complianceapp.AcknowledgeCommand{
			Segment1: "我已阅读并理解上述合规声明提醒",
			Segment2: "知悉相关法律风险",
			Segment3: "并确认自行承担部署运营和收费行为产生的法律责任",
			AdminID:  1,
			Username: "setup",
			ClientIP: "127.0.0.1",
		}))
	}
	return c
}

// rechargeSessionJWT 构造一段中段只带 exp 的无签名 JWT，供会话提交通过本地预校验（不验签）。
func rechargeSessionJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	claims, err := json.Marshal(map[string]any{"exp": exp.Unix(), "iat": exp.Add(-time.Minute).Unix()})
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(claims)
	return header + "." + payload + "."
}

// submitRechargeSession 经真实端点提交一条有效会话，返回回执 session_ref；
// Cookie / CSRF 与下单请求一致，供新单按 1:1 绑定。
func submitRechargeSession(t *testing.T, engine *gin.Engine, cookie, csrfToken string) string {
	t.Helper()
	jwt := rechargeSessionJWT(t, time.Now().Add(time.Hour))
	nested := fmt.Sprintf(
		`{"user":{"email":"buyer@example.com"},"account":{"id":"acct-1"},"accessToken":"%s","sessionToken":"sess-secret"}`,
		jwt,
	)
	nestedJSON, err := json.Marshal(nested)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/sessions", strings.NewReader(`{"session":`+string(nestedJSON)+`}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	req.Header.Set(csrf.TokenHeader, csrfToken)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "session submit body=%s", rec.Body.String())
	var out struct {
		Data struct {
			SessionRef string `json:"session_ref"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.NotEmpty(t, out.Data.SessionRef)
	return out.Data.SessionRef
}

func signTestAdminToken(t *testing.T, secret string, admin *admindomain.Admin, expiresAt time.Time) string {
	t.Helper()
	now := time.Now()
	claims := adminauthapp.JWTClaims{
		AdminID:      admin.ID,
		Username:     admin.Username,
		TokenVersion: admin.TokenVersion,
		Typ:          jwttoken.TypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-time.Second)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(secret))
	require.NoError(t, err)
	return signed
}

func doRechargeRequest(engine *gin.Engine, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func rechargeStatus(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		// 未注册路由回纯文本 404，非统一错误体；按业务码 0 处理，仅用于非 200 断言。
		return -1
	}
	return body.StatusCode
}

// TestRechargeRoutes 经真实 SetupRouter 校验后台授权矩阵：未登录 / 失效凭证 /
// 普通用户令牌 / 无权限角色拒绝，被授予角色放行；逐条覆盖 10 个 method/path 组合。
func TestRechargeRoutes(t *testing.T) {
	c := setupRechargeContainer(t)
	require.NotNil(t, c.AuthzService)

	adminRepo := adminstore.New(gormdb.DB)

	// 未分配任何角色的主体：应全部拒绝（401 已鉴权但无角色 → 403）。
	noRole := &admindomain.Admin{Username: "gpt-none", PasswordHash: "hash"}
	require.NoError(t, adminRepo.Create(noRole))

	// 只读审计角色：无充值后台策略，越权拒绝。
	readonly := &admindomain.Admin{Username: "gpt-readonly", PasswordHash: "hash"}
	require.NoError(t, adminRepo.Create(readonly))
	require.NoError(t, c.AuthzService.SetAdminRoles(readonly.ID, []string{"readonly_auditor"}))

	// 各放行角色各建一个主体，按策略授予。
	roleAdmins := map[string]*admindomain.Admin{}
	for _, role := range []string{"support", "integration", "finance", "operations"} {
		admin := &admindomain.Admin{Username: "gpt-" + role, PasswordHash: "hash"}
		require.NoError(t, adminRepo.Create(admin))
		require.NoError(t, c.AuthzService.SetAdminRoles(admin.ID, []string{role}))
		roleAdmins[role] = admin
	}

	engine := httpserver.SetupRouter(c.Config, c)
	secret := c.Config.JWT.SecretKey
	now := time.Now()

	for _, tc := range rechargeAdminCases() {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			// 未登录：401，不得为 200/500。
			rec := doRechargeRequest(engine, tc.method, tc.path, "")
			require.Equal(t, http.StatusUnauthorized, rechargeStatus(t, rec), "anonymous must be rejected: %s %s", tc.method, tc.path)

			// 畸形凭证：401。
			rec = doRechargeRequest(engine, tc.method, tc.path, "not-a-jwt")
			require.Equal(t, http.StatusUnauthorized, rechargeStatus(t, rec), "malformed token must be rejected")

			// 失效 / 过期凭证：401。
			expired := signTestAdminToken(t, secret, noRole, now.Add(-time.Hour))
			rec = doRechargeRequest(engine, tc.method, tc.path, expired)
			require.Equal(t, http.StatusUnauthorized, rechargeStatus(t, rec), "expired token must be rejected")

			// 普通商城用户令牌（无 admin_id）：401。
			guest := &admindomain.Admin{ID: 0, Username: "guest"}
			guestToken := signTestAdminToken(t, secret, guest, now.Add(time.Hour))
			rec = doRechargeRequest(engine, tc.method, tc.path, guestToken)
			require.Equal(t, http.StatusUnauthorized, rechargeStatus(t, rec), "non-admin token must be rejected")

			// 未分配角色：403。
			noRoleToken := signTestAdminToken(t, secret, noRole, now.Add(time.Hour))
			rec = doRechargeRequest(engine, tc.method, tc.path, noRoleToken)
			require.Equal(t, http.StatusForbidden, rechargeStatus(t, rec), "no-role subject must be forbidden")

			// 无充值策略的受限角色：403。
			readonlyToken := signTestAdminToken(t, secret, readonly, now.Add(time.Hour))
			rec = doRechargeRequest(engine, tc.method, tc.path, readonlyToken)
			require.Equal(t, http.StatusForbidden, rechargeStatus(t, rec), "readonly role must be forbidden")

			// 其他未授予角色一律拒绝。
			for _, other := range []string{"support", "integration", "finance", "operations"} {
				granted := false
				for _, allowed := range tc.allowed {
					if allowed == other {
						granted = true
						break
					}
				}
				if granted {
					continue
				}
				otherToken := signTestAdminToken(t, secret, roleAdmins[other], now.Add(time.Hour))
				rec = doRechargeRequest(engine, tc.method, tc.path, otherToken)
				require.Equal(t, http.StatusForbidden, rechargeStatus(t, rec), "role %s must be forbidden", other)
			}

			// 被授予角色放行：下游停装态可能返回业务错误，只要不是 401/403 即视为 RBAC 放行。
			for _, role := range tc.allowed {
				roleToken := signTestAdminToken(t, secret, roleAdmins[role], now.Add(time.Hour))
				rec = doRechargeRequest(engine, tc.method, tc.path, roleToken)
				code := rechargeStatus(t, rec)
				require.NotEqual(t, http.StatusUnauthorized, code, "role %s must pass auth: %s %s", role, tc.method, tc.path)
				require.NotEqual(t, http.StatusForbidden, code, "role %s must pass RBAC: %s %s", role, tc.method, tc.path)
			}
		})
	}
}

// TestRechargeRouteNoWildcardPolicy 校验策略集不存在 /* 之类通配把未授权路径放行，
// 且真实未注册后台路径不得被当作已授权路由放行。
func TestRechargeRouteNoWildcardPolicy(t *testing.T) {
	seeds := authz.BuiltinRoleSeeds()
	for _, seed := range seeds {
		for _, p := range seed.Policies {
			normalized := authz.NormalizeObject(p.Object)
			require.False(t, normalized == "/*" || normalized == "/admin/*",
				"wildcard policy %q must not authorize every admin path", p.Object)
		}
	}

	c := setupRechargeContainer(t)
	engine := httpserver.SetupRouter(c.Config, c)
	adminRepo := adminstore.New(gormdb.DB)
	support := &admindomain.Admin{Username: "gpt-wildcard", PasswordHash: "hash"}
	require.NoError(t, adminRepo.Create(support))
	require.NoError(t, c.AuthzService.SetAdminRoles(support.ID, []string{"support"}))
	token := signTestAdminToken(t, c.Config.JWT.SecretKey, support, time.Now().Add(time.Hour))

	// 不存在的后台路径：不得返回 200。
	rec := doRechargeRequest(engine, http.MethodGet, "/admin/gpt-recharge/route-that-does-not-exist", token)
	require.NotEqual(t, http.StatusOK, rechargeStatus(t, rec))
}

// TestRechargeUnknownOrderNoDoesNotLeakExistence 校验猜单号不泄露存在性：
// 不存在的任务 ID 返回 404，不回 500，也不区分"存在但无权"与"不存在"。
func TestRechargeUnknownOrderNoDoesNotLeakExistence(t *testing.T) {
	c := setupRechargeContainer(t)
	engine := httpserver.SetupRouter(c.Config, c)
	adminRepo := adminstore.New(gormdb.DB)
	support := &admindomain.Admin{Username: "gpt-leak", PasswordHash: "hash"}
	require.NoError(t, adminRepo.Create(support))
	require.NoError(t, c.AuthzService.SetAdminRoles(support.ID, []string{"support"}))
	token := signTestAdminToken(t, c.Config.JWT.SecretKey, support, time.Now().Add(time.Hour))

	rec := doRechargeRequest(engine, http.MethodGet, "/admin/gpt-recharge/orders/99999999", token)
	require.Equal(t, http.StatusNotFound, rechargeStatus(t, rec))
}

// TestRechargeCSRFGuard 校验浏览器写入口缺 CSRF 令牌被拒，合法令牌放行，GET 豁免。
func TestRechargeCSRFGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "csrf-secret-with-32-bytes-long-key-value"
	router := gin.New()
	router.Use(middleware.RechargeCsrfMiddleware(secret, gptcontract.DefaultTenantID))
	router.POST("/orders", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	router.GET("/plans", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	// Cookie 只放浏览器随机原值，令牌按服务端派生摘要签发（缺陷 35）。
	raw := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cookie := gptcontract.BrowserCookiePrefix + raw
	digest := gptcontract.DeriveBrowserDigest(gptcontract.DefaultTenantID, raw)
	validToken := csrf.Issue(secret, digest)

	// 无 Cookie：403。
	req := httptest.NewRequest(http.MethodPost, "/orders", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 有 Cookie 但缺令牌头：403。
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 令牌不匹配：403。
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	req.Header.Set(csrf.TokenHeader, "wrong-token")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 按别的原值派生出的令牌（不是本 Cookie 的摘要）：403。
	otherToken := csrf.Issue(secret, gptcontract.DeriveBrowserDigest(gptcontract.DefaultTenantID, strings.Repeat("f", 64)))
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	req.Header.Set(csrf.TokenHeader, otherToken)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 旧格式 Cookie（摘要|版本，无 b1. 前缀）：403，不得被当成原值派生。
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: digest + "|0"})
	req.Header.Set(csrf.TokenHeader, csrf.Issue(secret, digest))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 合法令牌：中间件放行。
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	req.Header.Set(csrf.TokenHeader, validToken)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// GET 豁免（无 Cookie / 无令牌）。
	req = httptest.NewRequest(http.MethodGet, "/plans", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}

// TestRechargeCORSWildcardWithCredentialsRejected 校验启动期拒绝通配来源 + 携带凭据。
func TestRechargeCORSWildcardWithCredentialsRejected(t *testing.T) {
	cfg := &config.Config{}
	cfg.CORS.AllowedOrigins = []string{"*"}
	cfg.CORS.AllowCredentials = true
	require.Error(t, cfg.CORS.Validate())

	cfg.CORS.AllowedOrigins = []string{"https://example.com"}
	cfg.CORS.AllowCredentials = true
	require.NoError(t, cfg.CORS.Validate())

	// 凭据模式必须配置白名单。
	cfg.CORS.AllowedOrigins = nil
	cfg.CORS.AllowCredentials = true
	require.Error(t, cfg.CORS.Validate())

	cfg.CORS.AllowedOrigins = []string{""}
	require.Error(t, cfg.CORS.Validate())
}

// TestRechargeStartupValidation 校验装配期 fail-closed 校验：
// 缺密钥 / 密钥同源 / 缺商户配置 / 版本非法 / 缺验款能力均拒绝；未启用不装配。
func TestRechargeStartupValidation(t *testing.T) {
	base := &container.Container{Config: &config.Config{}}
	base.Config.GptRecharge.Enabled = true
	base.Config.GptRecharge.AESSecret = "aes-secret-0123456789abcdef0123456789"
	base.Config.GptRecharge.ContactIndexSecret = "index-secret-0123456789abcdef0123456789"
	base.Config.GptRecharge.RecoveryCodeSecret = "recovery-secret-0123456789abcdef0123"
	base.Config.GptRecharge.CardSecretKey = "card-encrypt-key-35578"
	base.Config.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-35578"

	// 未启用：直接返回，不做校验
	disabled := &container.Container{Config: &config.Config{}}
	require.NoError(t, gptrechargebootstrap.Assemble(disabled))

	// 三把密钥同源：拒绝
	shared := &container.Container{Config: &config.Config{}}
	shared.Config.GptRecharge.Enabled = true
	shared.Config.GptRecharge.AESSecret = "same-secret-0123456789abcdef01234567"
	shared.Config.GptRecharge.ContactIndexSecret = "same-secret-0123456789abcdef01234567"
	shared.Config.GptRecharge.RecoveryCodeSecret = "same-secret-0123456789abcdef01234567"
	shared.Config.GptRecharge.CardSecretKey = "card-encrypt-key-54503"
	shared.Config.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-54503"
	require.Error(t, gptrechargebootstrap.Assemble(shared))

	// 缺商户标识：拒绝
	base.Config.GptRecharge.ProductID = ""
	base.Config.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	base.Config.GptRecharge.MerchantAPIKey = "api-key"
	base.Config.GptRecharge.EpayVersion = "v1"
	require.Error(t, gptrechargebootstrap.Assemble(base))

	// 版本非法：拒绝
	base.Config.GptRecharge.ProductID = "1001"
	base.Config.GptRecharge.EpayVersion = "v99"
	require.Error(t, gptrechargebootstrap.Assemble(base))

	// 配置齐全但注册表无验款器：拒绝（实现 Query 能力断言）
	base.Config.GptRecharge.EpayVersion = "v1"
	require.Error(t, gptrechargebootstrap.Assemble(base))

	// 空容器：拒绝
	require.Error(t, gptrechargebootstrap.Assemble(nil))
}

// TestRechargeDisabledGate 校验未启用时装配返回 nil 错误且不暴露领域服务。
func TestRechargeDisabledGate(t *testing.T) {
	c := &container.Container{Config: &config.Config{}}
	c.Config.GptRecharge.Enabled = false
	require.NoError(t, gptrechargebootstrap.Assemble(c))
	require.Nil(t, c.GptRechargeStore)
	require.Nil(t, c.GptRechargeAccess)
	require.Nil(t, c.GptRechargeRefund)

	handlers := gptrechargebootstrap.New(c)
	require.Nil(t, handlers.Storefront)
	require.Nil(t, handlers.Access)
	require.Nil(t, handlers.Admin)
}

// TestRechargeFinanceWriteBlockedWithoutCompliance 校验财务写端点挂在
// PaymentComplianceRequired 组后：合规声明未确认时，即使持有 finance 角色也返回 403。
func TestRechargeFinanceWriteBlockedWithoutCompliance(t *testing.T) {
	c := setupRechargeContainerCompliance(t, false)
	engine := httpserver.SetupRouter(c.Config, c)
	adminRepo := adminstore.New(gormdb.DB)
	finance := &admindomain.Admin{Username: "gpt-compliance", PasswordHash: "hash"}
	require.NoError(t, adminRepo.Create(finance))
	require.NoError(t, c.AuthzService.SetAdminRoles(finance.ID, []string{"finance"}))
	token := signTestAdminToken(t, c.Config.JWT.SecretKey, finance, time.Now().Add(time.Hour))

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/admin/gpt-recharge/receipts/1/begin-refund"},
		{http.MethodPost, "/admin/gpt-recharge/receipts/1/confirm-refund"},
		{http.MethodPost, "/admin/gpt-recharge/receipts/1/reversal"},
		{http.MethodPost, "/admin/gpt-recharge/receipts/1/resolve-unpaid-refund"},
	}
	for _, ep := range endpoints {
		rec := doRechargeRequest(engine, ep.method, ep.path, token)
		require.Equal(t, http.StatusForbidden, rechargeStatus(t, rec), "compliance must block %s", ep.path)
	}
}

// TestRechargeContainerInjectsRechargeProductID 校验真实 NewContainer 装配把配置中的
// product_id（字符串）解析为 uint 注入 OrderService，而不是留空由下单链路兜底。
func TestRechargeContainerInjectsRechargeProductID(t *testing.T) {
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

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.GptRecharge.Enabled = true
	cfg.GptRecharge.ProductID = "1001"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	require.Equal(t, uint(1001), c.OrderService.RechargeProductID())
}

// enabledOfflineQueue 订单队列测试替身：报告队列可用，超时取消入队仅计数，不连真实 Asynq/Redis。
type enabledOfflineQueue struct {
	enqueued int
}

func (q *enabledOfflineQueue) Enabled() bool { return true }

func (q *enabledOfflineQueue) EnqueueTimeoutCancel(uint, time.Duration) error {
	q.enqueued++
	return nil
}

func (q *enabledOfflineQueue) EnqueueStatusEmail(uint, string) error { return nil }

// readyAuthContract 授权契约能力替身：仅用于构造"契约已就绪"的测试场景，
// 生产装配（bootstrap/wiring.go）恒传上游真实适配器，其 AuthorizationContractReady()
// 在契约未落地前恒为 false，因此真实装配必然停售（缺陷 02）。
type readyAuthContract struct{}

func (readyAuthContract) AuthorizationContractReady() bool { return true }

// freshSaleCoordinator 协调器测试替身：队列启用、限流可达、心跳新鲜，使 ReadyForSale 通过，
// 离线不依赖共享 Redis。
type freshSaleCoordinator struct {
	alive time.Time
}

func (c *freshSaleCoordinator) EnqueueSubmit(uint, int, time.Duration) error { return nil }
func (c *freshSaleCoordinator) EnqueueQuery(uint, int, time.Duration) error  { return nil }
func (c *freshSaleCoordinator) EnqueueReconcile() error                      { return nil }
func (c *freshSaleCoordinator) SubmissionAllowed() bool                      { return true }
func (c *freshSaleCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (c *freshSaleCoordinator) ReleaseMerchantSlot(context.Context) {}
func (c *freshSaleCoordinator) MarkAlive(context.Context) error {
	c.alive = time.Now().UTC()
	return nil
}
func (c *freshSaleCoordinator) LastAlive(context.Context) (time.Time, error) { return c.alive, nil }
func (c *freshSaleCoordinator) QueueEnabled() bool                           { return true }
func (c *freshSaleCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return true, nil
}

// noopAlert 告警出口测试替身，丢弃告警。
type noopAlert struct{}

func (noopAlert) AlertRecharge(string, uint, int, string) {}

// recordingAlert 记录告警类别与详情，便于在集成用例里断言"哪一步失败"。
type recordingAlert struct {
	kinds   []string
	details []string
}

func (a *recordingAlert) AlertRecharge(kind string, _ uint, _ int, detail string) {
	a.kinds = append(a.kinds, kind)
	a.details = append(a.details, detail)
}

// seedRechargeEpayChannel 建一条启用的易支付支付宝渠道并返回 ID：目录可售、下单与
// 发起支付都按它判定收款资格（缺陷 N20），真实装配链路的用例必须像生产一样先配好。
func seedRechargeEpayChannel(t *testing.T, gatewayURL string) uint {
	t.Helper()
	channel := paymentdomain.PaymentChannel{
		ProviderType: constants.PaymentProviderEpay,
		ChannelType:  constants.PaymentChannelTypeAlipay,
		IsActive:     true,
		ConfigJSON: jsonmap.JSON{
			"merchant_id":  "M-E2E",
			"epay_version": "v1",
			"gateway_url":  gatewayURL,
		},
	}
	require.NoError(t, gormdb.DB.Create(&channel).Error)
	return channel.ID
}

// TestRechargeCheckoutThroughRealContainer 是 C1 闭合的端到端证据：经真实 container.NewContainer
// 与 gptrechargebootstrap.Assemble 装配，走真实 SetupRouter 发一次下单请求；队列与心跳为离线
// 替身（OrderService / ReconcileService 本身仍是生产实现，未被 mock）。断言父子单落库且
// biz_type=gpt_recharge、预留卡与任务行落库、返回的订单号可用。
func TestRechargeCheckoutThroughRealContainer(t *testing.T) {
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, migrations.AutoMigrate())

	// 种子：充值商品 1001、PLUS 套餐 SKU、一张可用内部卡。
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
	fp := "e2e-fp-plus"
	keyVer := "v1"
	card := cardsecretdomain.Secret{
		ProductID:   1001,
		SKUID:       sku.ID,
		Secret:      "e2e-sealed-plus-1",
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

	// 订单服务复用真实容器仓储，仅把队列端口替换为离线可用替身。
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
	// 开售闸门用真实补偿服务 + 新鲜心跳协调器替身。
	coord := &freshSaleCoordinator{alive: time.Now().UTC()}
	c.GptRechargeReconcile = gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          c.GptRechargeStore,
		Coordinator:    coord,
		Alerts:         noopAlert{},
		AuthCapability: readyAuthContract{},
	})

	engine := httpserver.SetupRouter(c.Config, c)

	// 1) 浏览器建立会话：拿访问 Cookie 与 CSRF 令牌。
	browserRec := httptest.NewRecorder()
	browserReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil)
	engine.ServeHTTP(browserRec, browserReq)
	require.Equal(t, http.StatusOK, browserRec.Code, "browser body=%s", browserRec.Body.String())
	var browserBody struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(browserRec.Body.Bytes(), &browserBody))
	require.NotEmpty(t, browserBody.Data.CSRFToken)
	var cookie string
	for _, ck := range browserRec.Result().Cookies() {
		if ck.Name == gpthttp.AccessCookieName {
			cookie = ck.Value
		}
	}
	require.NotEmpty(t, cookie)

	// 2) 真实下单：带访问 Cookie、CSRF 头、Idempotency-Key、联系方式。
	sessionRef := submitRechargeSession(t, engine, cookie, browserBody.Data.CSRFToken)
	orderReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders", strings.NewReader(fmt.Sprintf(`{"sku":"PLUS","contact":"buyer@example.com","session_ref":%q}`, sessionRef)))
	orderReq.Header.Set("Content-Type", "application/json")
	orderReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	orderReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
	orderReq.Header.Set("Idempotency-Key", "rk-e2e-1")
	orderRec := httptest.NewRecorder()
	engine.ServeHTTP(orderRec, orderReq)
	require.Equal(t, http.StatusOK, orderRec.Code, "order body=%s", orderRec.Body.String())

	var orderBody struct {
		Data struct {
			OrderID uint   `json:"order_id"`
			OrderNo string `json:"order_no"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderBody))
	require.NotZero(t, orderBody.Data.OrderID)
	require.NotEmpty(t, orderBody.Data.OrderNo)

	// 3) 落库断言：父子单 biz_type=gpt_recharge、预留卡、任务行。
	var parent orderdomain.Order
	require.NoError(t, gormdb.DB.First(&parent, orderBody.Data.OrderID).Error)
	require.Equal(t, constants.FulfillmentTypeGPTRecharge, parent.BizType)
	require.Equal(t, constants.OrderStatusPendingPayment, parent.Status)

	var children []orderdomain.Order
	require.NoError(t, gormdb.DB.Where("parent_id = ?", parent.ID).Find(&children).Error)
	require.Len(t, children, 1)
	require.Equal(t, constants.FulfillmentTypeGPTRecharge, children[0].BizType)

	var childItems []orderdomain.OrderItem
	require.NoError(t, gormdb.DB.Where("order_id = ?", children[0].ID).Find(&childItems).Error)
	require.Len(t, childItems, 1)
	require.Equal(t, constants.FulfillmentTypeGPTRecharge, childItems[0].FulfillmentType)
	require.Equal(t, sku.ID, childItems[0].SKUID)

	var reserved []cardsecretdomain.Secret
	require.NoError(t, gormdb.DB.Where("order_id = ? AND status = ?", children[0].ID, cardsecretdomain.StatusReserved).Find(&reserved).Error)
	require.Len(t, reserved, 1)
	require.Equal(t, sku.ID, reserved[0].SKUID)

	var task gptdomain.Task
	require.NoError(t, gormdb.DB.Where("parent_order_id = ?", parent.ID).First(&task).Error)
	require.Equal(t, children[0].ID, task.ChildOrderID)
	require.Equal(t, "rk-e2e-1", task.RequestKey)
	require.Equal(t, gptdomain.StatusPendingPayment, task.Status)

	require.Equal(t, 1, fakeQueue.enqueued, "timeout cancel task must be enqueued once")
}

// TestRechargeExpiredOrderSweptByReconcile 守住缺陷 37：超时取消靠下单后投递的延迟
// 消息触发，消息丢失（提交后宕机 / 队列清空）会让父单永远停在待支付、预留卡与未付
// 占位长期被占。这里模拟"消息从未到达"：真实下单后把父单到期时间推到过去、不让队列
// 投递任何消息，然后只跑一次真实补偿扫描，必须由它把父单按原到期时间关掉，并释放确切
// 预占卡、清未付占位、任务转 closed。
func TestRechargeExpiredOrderSweptByReconcile(t *testing.T) {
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
		Slug:            "gpt-recharge-plus-sweep",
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
	fp, keyVer := "sweep-fp-plus", "v1"
	card := cardsecretdomain.Secret{
		ProductID:   1001,
		SKUID:       sku.ID,
		Secret:      "sweep-sealed-plus-1",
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

	// 订单服务复用真实容器仓储；队列替身只计数，不执行任何投递——"消息丢失"由此成立。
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
	c.OrderService.SetRechargeExpiryChecker(c.PaymentService)
	coord := &freshSaleCoordinator{alive: time.Now().UTC()}
	// 扫描服务用真实装配的补偿实现，只是把协调器换成离线替身；ExpiredOrders 沿用
	// Assemble 装配的真实订单关单端口（不在测试里另造适配器，避免绕过接线）。
	alerts := &recordingAlert{}
	c.GptRechargeReconcile = gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          c.GptRechargeStore,
		Coordinator:    coord,
		Alerts:         alerts,
		AuthCapability: readyAuthContract{},
		// 关单端口用真实适配器（生产同一实现）：补偿扫描必须与超时取消消息走同一入口。
		ExpiredOrders: gptrechargebootstrap.NewOrderExpiredCanceller(c.OrderService),
	})

	engine := httpserver.SetupRouter(c.Config, c)

	browserRec := httptest.NewRecorder()
	engine.ServeHTTP(browserRec, httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil))
	require.Equal(t, http.StatusOK, browserRec.Code, "browser body=%s", browserRec.Body.String())
	var browserBody struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(browserRec.Body.Bytes(), &browserBody))
	var cookie string
	for _, ck := range browserRec.Result().Cookies() {
		if ck.Name == gpthttp.AccessCookieName {
			cookie = ck.Value
		}
	}
	require.NotEmpty(t, cookie)

	sessionRef := submitRechargeSession(t, engine, cookie, browserBody.Data.CSRFToken)
	orderReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders", strings.NewReader(fmt.Sprintf(`{"sku":"PLUS","contact":"buyer@example.com","session_ref":%q}`, sessionRef)))
	orderReq.Header.Set("Content-Type", "application/json")
	orderReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	orderReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
	orderReq.Header.Set("Idempotency-Key", "rk-sweep-1")
	orderRec := httptest.NewRecorder()
	engine.ServeHTTP(orderRec, orderReq)
	require.Equal(t, http.StatusOK, orderRec.Code, "order body=%s", orderRec.Body.String())
	var orderBody struct {
		Data struct {
			OrderID uint `json:"order_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderBody))
	require.NotZero(t, orderBody.Data.OrderID)

	var parent orderdomain.Order
	require.NoError(t, gormdb.DB.First(&parent, orderBody.Data.OrderID).Error)
	require.Equal(t, constants.OrderStatusPendingPayment, parent.Status)
	var children []orderdomain.Order
	require.NoError(t, gormdb.DB.Where("parent_id = ?", parent.ID).Find(&children).Error)
	require.Len(t, children, 1)
	var task gptdomain.Task
	require.NoError(t, gormdb.DB.Where("parent_order_id = ?", parent.ID).First(&task).Error)
	require.Equal(t, gptdomain.StatusPendingPayment, task.Status)
	require.NotNil(t, task.PendingSlot)

	// "取消消息从未到达"：把父单到期时间推到过去，队列里没有任何待处理消息。
	expiredAt := time.Now().Add(-10 * time.Minute)
	require.NoError(t, gormdb.DB.Model(&orderdomain.Order{}).Where("id = ?", parent.ID).
		Update("expires_at", expiredAt).Error)

	// 粗筛必须真的把这单找出来（订单表时间列按本地时区落库，SQL 层不做时间比较）。
	swept, err := c.GptRechargeStore.ListExpiredPendingParents(time.Now(), 0, 10)
	require.NoError(t, err)
	require.Len(t, swept, 1, "sweep must see the only pending recharge parent")
	require.Equal(t, parent.ID, swept[0].ParentOrderID)
	require.WithinDuration(t, expiredAt, swept[0].ExpiresAt, time.Second, "expiry must round-trip for the caller's due check")

	require.NoError(t, c.GptRechargeReconcile.Reconcile(context.Background(), time.Now()))
	require.NotContains(t, alerts.kinds, "expired_order_cancel_failed",
		"the sweep must cancel the expired parent, alerts=%v details=%v", alerts.kinds, alerts.details)

	var reloadedParent, reloadedChild orderdomain.Order
	require.NoError(t, gormdb.DB.First(&reloadedParent, parent.ID).Error)
	require.Equal(t, constants.OrderStatusCanceled, reloadedParent.Status, "expired unpaid parent must be canceled by the sweep")
	require.NoError(t, gormdb.DB.First(&reloadedChild, children[0].ID).Error)
	require.Equal(t, constants.OrderStatusCanceled, reloadedChild.Status)
	// 按原到期时间处置：取消时间必须落在原到期时间之后，且不能被"扫描时刻"重写成未来期限。
	require.NotNil(t, reloadedParent.CanceledAt)
	require.False(t, reloadedParent.CanceledAt.Before(expiredAt), "cancel must not precede the original expiry")

	var reloadedTask gptdomain.Task
	require.NoError(t, gormdb.DB.First(&reloadedTask, task.ID).Error)
	require.Equal(t, gptdomain.StatusClosed, reloadedTask.Status, "task must be closed with the order")
	require.Nil(t, reloadedTask.PendingSlot, "pending slot must be released")

	var reloadedCard cardsecretdomain.Secret
	require.NoError(t, gormdb.DB.First(&reloadedCard, card.ID).Error)
	require.Equal(t, cardsecretdomain.StatusAvailable, reloadedCard.Status, "reserved card must be released back to available")
	require.Nil(t, reloadedCard.OrderID)
	require.Nil(t, reloadedCard.ReservedAt)

	// 幂等：再扫一轮不得报错，也不得产生第二张卡或把订单改回待支付。
	require.NoError(t, c.GptRechargeReconcile.Reconcile(context.Background(), time.Now()))
	var afterAgain orderdomain.Order
	require.NoError(t, gormdb.DB.First(&afterAgain, parent.ID).Error)
	require.Equal(t, constants.OrderStatusCanceled, afterAgain.Status)
	var cards []cardsecretdomain.Secret
	require.NoError(t, gormdb.DB.Find(&cards).Error)
	require.Len(t, cards, 1)
}

// TestRechargeSaleOffKeepsExistingCapability 守住缺陷 14：关闭总开关后，装配仍然成立
// （存量订单可查看 / 核对 / 售后），只把"新收款"关掉；同时整站启动不受影响。
func TestRechargeSaleOffKeepsExistingCapability(t *testing.T) {
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, migrations.AutoMigrate())

	// 商品已下架：不得阻断启动，只让"新售"不可用。
	product := productdomain.Product{
		ID:              1001,
		Slug:            "gpt-recharge-plus-off",
		TitleJSON:       jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        false,
	}
	require.NoError(t, gormdb.DB.Create(&product).Error)

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.GptRecharge.Enabled = false
	cfg.GptRecharge.ProductID = "1001"
	cfg.GptRecharge.AESSecret = "recharge-aes-secret-value"
	cfg.GptRecharge.ContactIndexSecret = "recharge-index-secret-value"
	cfg.GptRecharge.RecoveryCodeSecret = "recharge-recovery-secret-value"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-09205"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-09205"
	cfg.GptRecharge.MerchantBaseURL = "https://merchant.example.com"
	cfg.GptRecharge.MerchantAPIKey = "merchant-api-key"
	cfg.GptRecharge.EpayVersion = "v1"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err, "商品下架 + 关闭总开关也不得让容器装配失败")

	// 存量能力：领域服务与 HTTP 入口都要装配出来，才能查看 / 核对 / 售后。
	require.NoError(t, gptrechargebootstrap.Assemble(c))
	require.NotNil(t, c.GptRechargeStore, "关闭总开关后仍须装配仓储以支持存量核对")
	require.NotNil(t, c.GptRechargeReconcile)
	handlers := gptrechargebootstrap.New(c)
	require.NotNil(t, handlers.Storefront, "关闭总开关后仍须保留前台存量订单入口")
	require.NotNil(t, handlers.Admin, "关闭总开关后仍须保留后台售后入口")

	// 新收款：开售闸门按总开关拒绝。
	require.ErrorIs(t, c.GptRechargeReconcile.ReadyForSale(context.Background()), gptapplication.ErrSaleDisabled)
}

// TestRechargeRealAssemblyBlocksSaleWithoutAuthorizationContract 守住缺陷 02：
// 总开关打开、队列启用、心跳新鲜都不足以开售——上游受托授权契约未交付时，真实装配的
// 销售闸门必须直接拒绝新收款（下单与发起支付共用同一闸门），避免"收款却无法充值"。
func TestRechargeRealAssemblyBlocksSaleWithoutAuthorizationContract(t *testing.T) {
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
		Slug:            "gpt-recharge-plus-contract",
		TitleJSON:       jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	require.NoError(t, gormdb.DB.Create(&product).Error)

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.GptRecharge.Enabled = true
	cfg.GptRecharge.ProductID = "1001"
	cfg.GptRecharge.AESSecret = "recharge-aes-secret-value"
	cfg.GptRecharge.ContactIndexSecret = "recharge-index-secret-value"
	cfg.GptRecharge.RecoveryCodeSecret = "recharge-recovery-secret-value"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-09205"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-09205"
	cfg.GptRecharge.MerchantBaseURL = "https://merchant.example.com"
	cfg.GptRecharge.MerchantAPIKey = "merchant-api-key"
	cfg.GptRecharge.EpayVersion = "v1"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	require.NoError(t, gptrechargebootstrap.Assemble(c))
	require.NotNil(t, c.GptRechargeReconcile)

	// 先受权打开开售开关：本用例验证的是"开关已开、契约未交付仍必须停售"，
	// 不能靠开关关闭把契约闸门的断言掩盖掉。
	require.NotNil(t, c.GptRechargeSaleSwitch)
	_, err = c.GptRechargeSaleSwitch.Set(1, true, "authorization-contract gate test")
	require.NoError(t, err)

	// 真实装配的闸门：不依赖心跳 / 队列就绪，直接以"授权契约缺失"停售。
	err = c.GptRechargeReconcile.ReadyForSale(context.Background())
	require.ErrorIs(t, err, gptapplication.ErrSaleAuthorizationUnavailable,
		"契约未交付时即使开关打开也必须停售，实际 err=%v", err)

	// 上游核验授权仍是拒绝桩：不得出现"能核验授权"的假象。
	merchantClient, mErr := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL: cfg.GptRecharge.MerchantBaseURL,
		APIKey:  cfg.GptRecharge.MerchantAPIKey,
	})
	require.NoError(t, mErr)
	require.False(t, merchantClient.AuthorizationContractReady())
}

// countingEpayGateway 假易支付网关：实现验款能力 + 建单，记录外呼次数与入参，
// 让"真实容器 + 真实建单器"链路可以在离线环境验证（缺陷 03）。
type countingEpayGateway struct {
	mu        sync.Mutex
	creates   int
	orderNos  []string
	callError error
}

func (g *countingEpayGateway) Type() string                              { return constants.PaymentProviderEpay }
func (g *countingEpayGateway) ValidateConfig(jsonmap.JSON, string) error { return nil }
func (g *countingEpayGateway) VerifyRecharge(jsonmap.JSON, map[string][]string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}
func (g *countingEpayGateway) QueryRecharge(context.Context, jsonmap.JSON, string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

func (g *countingEpayGateway) CreatePayment(_ context.Context, _ jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.creates++
	g.orderNos = append(g.orderNos, input.OrderNo)
	if g.callError != nil {
		return nil, g.callError
	}
	return &paymentcontract.GatewayCreateResult{RedirectURL: "https://epay.example.com/pay/" + input.OrderNo}, nil
}

func (g *countingEpayGateway) snapshot() (int, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.creates, append([]string(nil), g.orderNos...)
}

// TestRechargePayThroughRealContainerUsesSingleAttempt 守住缺陷 03：
// 生产容器必须真的接上建单器；买家双击只产生一条有效尝试与一次外呼，
// 且外呼用的是这条尝试已落库的原网关单号（早到回调才能认领同一行）。
func TestRechargePayThroughRealContainerUsesSingleAttempt(t *testing.T) {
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
		Slug:            "gpt-recharge-plus-pay",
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
	fp, keyVer := "pay-fp-plus", "v1"
	card := cardsecretdomain.Secret{
		ProductID:   1001,
		SKUID:       sku.ID,
		Secret:      "pay-sealed-plus-1",
		Status:      cardsecretdomain.StatusAvailable,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &fp,
		KeyVersion:  &keyVer,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	require.NoError(t, gormdb.DB.Create(&card).Error)

	channel := paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON: jsonmap.JSON{
			"merchant_id":  "merchant-001",
			"epay_version": "v1",
			"gateway_url":  "https://epay.example.com",
		},
		IsActive:  true,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	require.NoError(t, gormdb.DB.Create(&channel).Error)

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.GptRecharge.Enabled = true
	cfg.GptRecharge.ProductID = "1001"
	cfg.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	cfg.GptRecharge.MerchantAPIKey = "test-merchant-key"
	cfg.GptRecharge.EpayVersion = "v1"
	cfg.GptRecharge.EpayChannelID = channel.ID
	cfg.GptRecharge.AESSecret = "integration-aes-secret-0123456789abcdef01234567"
	cfg.GptRecharge.ContactIndexSecret = "integration-index-secret-0123456789abcdef01"
	cfg.GptRecharge.RecoveryCodeSecret = "integration-recovery-secret-0123456789abcdef"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-49063"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-49063"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	gateway := &countingEpayGateway{}
	c.PaymentProviderRegistry.Register(constants.PaymentProviderEpay, "", gateway)
	require.NoError(t, gptrechargebootstrap.Assemble(c), "建单器已在容器内装配，装配期断言必须通过")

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
		SaleSwitch:     saleSwitchOpen{},
		Store:          c.GptRechargeStore,
		Coordinator:    coord,
		Alerts:         noopAlert{},
		AuthCapability: readyAuthContract{},
	})

	engine := httpserver.SetupRouter(c.Config, c)

	browserRec := httptest.NewRecorder()
	browserReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil)
	engine.ServeHTTP(browserRec, browserReq)
	require.Equal(t, http.StatusOK, browserRec.Code, "browser body=%s", browserRec.Body.String())
	var browserBody struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(browserRec.Body.Bytes(), &browserBody))
	require.NotEmpty(t, browserBody.Data.CSRFToken)
	var cookie string
	for _, ck := range browserRec.Result().Cookies() {
		if ck.Name == gpthttp.AccessCookieName {
			cookie = ck.Value
		}
	}
	require.NotEmpty(t, cookie)

	sessionRef := submitRechargeSession(t, engine, cookie, browserBody.Data.CSRFToken)
	orderReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders", strings.NewReader(fmt.Sprintf(`{"sku":"PLUS","contact":"buyer@example.com","session_ref":%q}`, sessionRef)))
	orderReq.Header.Set("Content-Type", "application/json")
	orderReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	orderReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
	orderReq.Header.Set("Idempotency-Key", "rk-pay-1")
	orderRec := httptest.NewRecorder()
	engine.ServeHTTP(orderRec, orderReq)
	require.Equal(t, http.StatusOK, orderRec.Code, "order body=%s", orderRec.Body.String())
	var orderBody struct {
		Data struct {
			OrderID uint   `json:"order_id"`
			OrderNo string `json:"order_no"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderBody))
	require.NotZero(t, orderBody.Data.OrderID)
	require.NotEmpty(t, orderBody.Data.OrderNo)

	payTwice := func() (string, string) {
		payReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/gpt-recharge/orders/%s/pay", orderBody.Data.OrderNo), nil)
		payReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
		payReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
		payRec := httptest.NewRecorder()
		engine.ServeHTTP(payRec, payReq)
		require.Equal(t, http.StatusOK, payRec.Code, "pay body=%s", payRec.Body.String())
		var body struct {
			Data struct {
				PayURL         string `json:"pay_url"`
				GatewayOrderNo string `json:"gateway_order_no"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(payRec.Body.Bytes(), &body))
		return body.Data.PayURL, body.Data.GatewayOrderNo
	}

	payURL, gatewayNo := payTwice()
	require.NotEmpty(t, payURL, "建单器已装配，必须返回可跳转链接")
	require.NotEmpty(t, gatewayNo)
	_, secondGatewayNo := payTwice()
	require.Equal(t, gatewayNo, secondGatewayNo, "双击必须复用同一尝试")

	creates, orderNos := gateway.snapshot()
	require.Equal(t, 1, creates, "双击只允许一次上游建单")
	require.Equal(t, []string{gatewayNo}, orderNos, "建单必须使用已落库的原网关单号")

	var attempts []paymentdomain.Payment
	require.NoError(t, gormdb.DB.Where("order_id = ?", orderBody.Data.OrderID).Find(&attempts).Error)
	require.Len(t, attempts, 1, "双击不得产生第二条支付尝试")
	require.Equal(t, gatewayNo, attempts[0].GatewayOrderNo)
	require.NotEmpty(t, attempts[0].PayURL, "链接必须回写到这条尝试")
}

// configStrictEpayGateway 是"按真实适配器口径校验配置"的本地假网关（缺陷 04）：
// 查单前用真实易支付适配器的 ParseConfig + ValidateConfig 校验收到的配置，
// 配置不完整（缺商户密钥 / 回调地址 / 网关地址）就直接失败，等价于真实适配器
// 发请求前的行为。
type configStrictEpayGateway struct {
	mu      sync.Mutex
	queries int
	raw     jsonmap.JSON
}

func (g *configStrictEpayGateway) Type() string                              { return constants.PaymentProviderEpay }
func (g *configStrictEpayGateway) ValidateConfig(jsonmap.JSON, string) error { return nil }

func (g *configStrictEpayGateway) VerifyRecharge(jsonmap.JSON, map[string][]string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

func (g *configStrictEpayGateway) QueryRecharge(_ context.Context, raw jsonmap.JSON, gatewayNo string) (paymentcontract.EpayEvidence, error) {
	cfg, err := epay.ParseConfig(raw)
	if err != nil {
		return paymentcontract.EpayEvidence{}, err
	}
	if err := epay.ValidateConfig(cfg); err != nil {
		return paymentcontract.EpayEvidence{}, err
	}
	g.mu.Lock()
	g.queries++
	g.raw = raw
	g.mu.Unlock()
	return paymentcontract.EpayEvidence{
		MerchantID:     strings.TrimSpace(cfg.MerchantID),
		GatewayOrderNo: gatewayNo,
		TradeNo:        "T-Q-CONFIG",
		PaymentType:    constants.PaymentChannelTypeAlipay,
		AmountRaw:      "100.00",
		Currency:       "CNY",
		Source:         paymentcontract.EpayEvidenceSourceQuery,
		ProofKind:      paymentcontract.EpayProofQueryKeyAuthenticated,
		Status:         constants.EpayTradeStatusSuccess,
	}, nil
}

func (g *configStrictEpayGateway) CreatePayment(_ context.Context, _ jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	// 与真实易支付一致：建单即返回渠道交易号，后续查单必须回报同一个交易号。
	return &paymentcontract.GatewayCreateResult{
		RedirectURL: "https://epay.example.com/pay/" + input.OrderNo,
		ProviderRef: "T-Q-CONFIG",
	}, nil
}

func (g *configStrictEpayGateway) snapshot() (int, jsonmap.JSON) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.queries, g.raw
}

// TestRechargeRecheckUsesChannelGatewayConfig 守住缺陷 04：真实容器里的主动查单必须
// 带着原渠道的完整网关配置（含签名密钥与回调地址）出去，真实适配器口径校验通过并完成归属。
func TestRechargeRecheckUsesChannelGatewayConfig(t *testing.T) {
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	sqlDB, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, migrations.AutoMigrate())

	product := productdomain.Product{
		ID:              1002,
		Slug:            "gpt-recharge-plus-query",
		TitleJSON:       jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	require.NoError(t, gormdb.DB.Create(&product).Error)
	sku := productdomain.ProductSKU{
		ProductID:        1002,
		SKUCode:          "PLUS",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		CostPriceAmount:  money.FromDecimal(decimal.NewFromInt(50)),
		IsActive:         true,
		ManualStockTotal: constants.ManualStockUnlimited,
	}
	require.NoError(t, gormdb.DB.Create(&sku).Error)
	fp, keyVer := "query-fp-plus", "v1"
	card := cardsecretdomain.Secret{
		ProductID:   1002,
		SKUID:       sku.ID,
		Secret:      "query-sealed-plus-1",
		Status:      cardsecretdomain.StatusAvailable,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &fp,
		KeyVersion:  &keyVer,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	require.NoError(t, gormdb.DB.Create(&card).Error)

	channel := paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON: jsonmap.JSON{
			"merchant_id":  "merchant-001",
			"epay_version": "v1",
			"merchant_key": "channel-merchant-key-001",
			"gateway_url":  "https://gw.epay.example.net",
			"notify_url":   "https://shop.example.com/api/v1/payments/epay/notify?channel=9",
			"return_url":   "https://shop.example.com/recharge/return",
		},
		IsActive:  true,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	require.NoError(t, gormdb.DB.Create(&channel).Error)

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.GptRecharge.Enabled = true
	cfg.GptRecharge.ProductID = "1002"
	cfg.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	cfg.GptRecharge.MerchantAPIKey = "test-merchant-key"
	cfg.GptRecharge.EpayVersion = "v1"
	cfg.GptRecharge.EpayChannelID = channel.ID
	cfg.GptRecharge.AESSecret = "integration-aes-secret-0123456789abcdef01234567"
	cfg.GptRecharge.ContactIndexSecret = "integration-index-secret-0123456789abcdef01"
	cfg.GptRecharge.RecoveryCodeSecret = "integration-recovery-secret-0123456789abcdef"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-49063"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-49063"

	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	gateway := &configStrictEpayGateway{}
	c.PaymentProviderRegistry.Register(constants.PaymentProviderEpay, "", gateway)
	require.NoError(t, gptrechargebootstrap.Assemble(c))

	c.OrderService = orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:         c.OrderStore,
		ProductStore:       c.ProductRepo,
		ProductSKUStore:    c.ProductSKURepo,
		Queue:              &enabledOfflineQueue{},
		SettingService:     c.SettingService,
		RiskControlService: c.OrderRiskControlService,
		RechargeProductID:  1002,
	})
	c.OrderService.SetRechargeCollectability(c.GptRechargeService)
	c.GptRechargeReconcile = gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          c.GptRechargeStore,
		Coordinator:    &freshSaleCoordinator{alive: time.Now().UTC()},
		Alerts:         noopAlert{},
		AuthCapability: readyAuthContract{},
	})

	engine := httpserver.SetupRouter(c.Config, c)

	browserRec := httptest.NewRecorder()
	engine.ServeHTTP(browserRec, httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil))
	require.Equal(t, http.StatusOK, browserRec.Code, "browser body=%s", browserRec.Body.String())
	var browserBody struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(browserRec.Body.Bytes(), &browserBody))
	var cookie string
	for _, ck := range browserRec.Result().Cookies() {
		if ck.Name == gpthttp.AccessCookieName {
			cookie = ck.Value
		}
	}
	require.NotEmpty(t, cookie)

	sessionRef := submitRechargeSession(t, engine, cookie, browserBody.Data.CSRFToken)
	orderReq := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders", strings.NewReader(fmt.Sprintf(`{"sku":"PLUS","contact":"buyer@example.com","session_ref":%q}`, sessionRef)))
	orderReq.Header.Set("Content-Type", "application/json")
	orderReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	orderReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
	orderReq.Header.Set("Idempotency-Key", "rk-query-1")
	orderRec := httptest.NewRecorder()
	engine.ServeHTTP(orderRec, orderReq)
	require.Equal(t, http.StatusOK, orderRec.Code, "order body=%s", orderRec.Body.String())
	var orderBody struct {
		Data struct {
			OrderID uint   `json:"order_id"`
			OrderNo string `json:"order_no"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderBody))
	require.NotZero(t, orderBody.Data.OrderID)

	payReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/gpt-recharge/orders/%s/pay", orderBody.Data.OrderNo), nil)
	payReq.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: cookie})
	payReq.Header.Set(csrf.TokenHeader, browserBody.Data.CSRFToken)
	payRec := httptest.NewRecorder()
	engine.ServeHTTP(payRec, payReq)
	require.Equal(t, http.StatusOK, payRec.Code, "pay body=%s", payRec.Body.String())

	var attempts []paymentdomain.Payment
	require.NoError(t, gormdb.DB.Where("order_id = ?", orderBody.Data.OrderID).Find(&attempts).Error)
	require.Len(t, attempts, 1)

	// 容器构造时验款器取自注册表里的真实适配器；这里换成"按真实适配器口径校验配置"
	// 的本地假网关，等价于真实适配器发请求前的配置校验，且离线可跑。
	creator, err := rechargecreator.New(rechargecreator.Options{
		Payments: c.PaymentStore,
		Channels: c.PaymentChannelStore,
		Orders:   c.OrderStore,
		Registry: c.PaymentProviderRegistry,
	})
	require.NoError(t, err)
	c.GptRechargeService = gptrechargeapp.NewService(gptrechargeapp.Options{
		Config: gptrechargeapp.Config{
			Enabled:         true,
			ProductID:       "1002",
			EpayChannelID:   channel.ID,
			EpayVersion:     "v1",
			MerchantBaseURL: cfg.GptRecharge.MerchantBaseURL,
		},
		PaymentStore: c.PaymentStore,
		ChannelStore: c.PaymentChannelStore,
		Creator:      creator,
		Verifier:     gateway,
	})

	require.NoError(t, c.GptRechargeService.RecheckRechargePayment(context.Background(), attempts[0].ID))
	queries, raw := gateway.snapshot()
	require.Equal(t, 1, queries, "主动查单必须真的外呼一次")
	require.Equal(t, "https://gw.epay.example.net", raw["gateway_url"], "查单必须用渠道网关地址，而不是充值商户地址")
	require.Equal(t, "channel-merchant-key-001", raw["merchant_key"], "查单必须带渠道商户密钥")
	require.Equal(t, "https://shop.example.com/api/v1/payments/epay/notify?channel=9", raw["notify_url"])

	var reloaded paymentdomain.Payment
	require.NoError(t, gormdb.DB.First(&reloaded, attempts[0].ID).Error)
	require.Equal(t, constants.PaymentStatusSuccess, reloaded.Status, "查单命中后必须完成归属")
	for _, key := range []string{"merchant_key", "private_key", "platform_public_key"} {
		_, has := reloaded.ProviderPayload[key]
		require.False(t, has, "支付尝试快照不得保存 %s", key)
	}

	// 缺陷 36：另一台浏览器对别人的单主动查单 → 与不存在的单号给出同一结果。
	// 未授权请求在归属校验处就被拒，不会再走到任何网关查询（外呼计数的正例在上面）。
	other := establishBrowser(t, engine, nil)
	otherRec := postWithSession(engine, "/api/v1/gpt-recharge/orders/"+orderBody.Data.OrderNo+"/recheck", other, other.csrfToken)
	require.Equal(t, http.StatusNotFound, rechargeStatus(t, otherRec), "other browser recheck body=%s", otherRec.Body.String())
	unknownRec := postWithSession(engine, "/api/v1/gpt-recharge/orders/DJ-NOT-EXIST-0001/recheck", other, other.csrfToken)
	require.Equal(t, http.StatusNotFound, rechargeStatus(t, unknownRec), "unknown recheck body=%s", unknownRec.Body.String())
	require.Equal(t, rechargeMessage(t, otherRec), rechargeMessage(t, unknownRec),
		"non-owner and unknown order must be indistinguishable")
	// 外呼计数不能只靠正例：非持有人与未知单号的两次请求都不允许让服务端替买家
	// 打任何一次真实查单（同一份 gateway 计数，正例已消耗 1 次）。
	otherQueries, _ := gateway.snapshot()
	require.Equal(t, 1, otherQueries, "unauthorized recheck must not reach the gateway")
}

// TestRechargeCardSecretImportThroughRealContainer 守住缺陷 08 的装配侧：
// 真实容器必须把 gpt_recharge 的专用加密/指纹密钥注入卡密服务，
// 内部卡才能按策略加密入库；否则导入一律被拒（原先连卡都进不来）。
func TestRechargeCardSecretImportThroughRealContainer(t *testing.T) {
	c := setupRechargeContainer(t)

	product := productdomain.Product{
		ID:              1001,
		Slug:            "gpt-recharge-card-import",
		TitleJSON:       jsonmap.JSON{"zh": "PLUS"},
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	require.NoError(t, gormdb.DB.Create(&product).Error)
	sku := productdomain.ProductSKU{
		ProductID:   1001,
		SKUCode:     "PLUS",
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		IsActive:    true,
	}
	require.NoError(t, gormdb.DB.Create(&sku).Error)

	const plaintext = "PLUS-CONTAINER-0001"
	batch, created, err := c.CardSecretService.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
		ProductID: product.ID,
		SKUID:     sku.ID,
		Secrets:   []string{plaintext},
	})
	require.NoError(t, err, "容器已注入卡密策略，内部卡必须能入库（缺陷 08）")
	require.NotNil(t, batch)
	require.Equal(t, 1, created)

	var row cardsecretdomain.Secret
	require.NoError(t, gormdb.DB.First(&row).Error)
	require.NotEqual(t, plaintext, row.Secret, "库内必须是密文")
	require.Equal(t, cardsecretdomain.PurposeRecharge, row.Purpose)
	require.NotNil(t, row.Fingerprint)
	require.NotNil(t, row.KeyVersion)

	policy := c.CardSecretPolicy()
	require.NotNil(t, policy)
	opened, err := policy.Open(row.Secret)
	require.NoError(t, err)
	require.Equal(t, plaintext, opened, "用容器策略必须能解回原码体")
}

func rechargeMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Msg string `json:"msg"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body.Msg
}

// TestReadinessTracksPrimaryDB 锁定探针语义分层：
//   - /ready 以主库为硬依赖：主库不可用返回 503，并在 checks 里给出 database 明细；
//   - /health 是 liveness：不碰任何外部依赖，主库关闭后仍必须 200；
//   - /ready 的 status 取值（ready/unavailable）保持兼容，checks/degraded 只是增量字段。
func TestReadinessTracksPrimaryDB(t *testing.T) {
	c := setupRechargeContainer(t)
	engine := httpserver.SetupRouter(c.Config, c)
	probe := func(path string) (int, map[string]interface{}) {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		return rec.Code, payload
	}
	readinessCheck := func(t *testing.T, payload map[string]interface{}, name string) map[string]interface{} {
		t.Helper()
		checks, ok := payload["checks"].([]interface{})
		require.True(t, ok, "checks 必须存在且为数组: %v", payload)
		for _, raw := range checks {
			check, isMap := raw.(map[string]interface{})
			require.True(t, isMap, "checks 元素必须是对象: %v", raw)
			if check["name"] == name {
				return check
			}
		}
		t.Fatalf("checks 缺少 %q: %v", name, checks)
		return nil
	}

	code, payload := probe("/ready")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "ready", payload["status"])
	require.Equal(t, true, readinessCheck(t, payload, "database")["ok"])
	require.Equal(t, true, readinessCheck(t, payload, "database")["required"])
	_, hasDegraded := payload["degraded"]
	require.True(t, hasDegraded, "degraded 必须是稳定字段: %v", payload)

	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	require.NoError(t, db.Close())

	code, payload = probe("/ready")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, "unavailable", payload["status"])
	database := readinessCheck(t, payload, "database")
	require.Equal(t, false, database["ok"])
	require.Equal(t, true, database["required"])
	require.NotEmpty(t, database["detail"], "主库不可用应给出原因明细")
	// 503 也要带稳定的 degraded 形状（空数组而不是 null/缺字段），便于脚本与告警统一解析。
	degraded, ok := payload["degraded"].([]interface{})
	require.True(t, ok, "503 响应必须带 degraded 数组: %v", payload)
	require.Empty(t, degraded, "未配置 Redis 时 503 不该有降级明细")

	healthCode, healthPayload := probe("/health")
	require.Equal(t, http.StatusOK, healthCode, "/health 不得依赖主库")
	require.Equal(t, "ok", healthPayload["status"])
}
