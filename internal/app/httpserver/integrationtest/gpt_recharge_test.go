package integrationtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/app/httpserver/middleware"
	"github.com/dujiao-next/internal/bootstrap/database/migrations"
	gptrechargebootstrap "github.com/dujiao-next/internal/bootstrap/gptrecharge"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/csrf"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// rechargeAdminCase 一条后台授权矩阵用例：method/path 与放行角色。
type rechargeAdminCase struct {
	method   string
	path     string
	allowed  []string
	denyOnly []string
}

func rechargeAdminCases() []rechargeAdminCase {
	return []rechargeAdminCase{
		{method: "GET", path: "/admin/gpt-recharge/orders", allowed: []string{"support", "integration", "finance"}},
		{method: "GET", path: "/admin/gpt-recharge/orders/1", allowed: []string{"support", "integration", "finance"}},
		{method: "POST", path: "/admin/gpt-recharge/orders/1/contact", allowed: []string{"support"}},
		{method: "POST", path: "/admin/gpt-recharge/orders/1/query", allowed: []string{"integration"}},
		{method: "POST", path: "/admin/gpt-recharge/orders/1/review", allowed: []string{"integration"}},
		{method: "GET", path: "/admin/gpt-recharge/receipts", allowed: []string{"finance"}},
		{method: "POST", path: "/admin/gpt-recharge/receipts/1/begin-refund", allowed: []string{"finance"}},
		{method: "POST", path: "/admin/gpt-recharge/receipts/1/confirm-refund", allowed: []string{"finance"}},
		{method: "POST", path: "/admin/gpt-recharge/receipts/1/reversal", allowed: []string{"finance"}},
		{method: "POST", path: "/admin/gpt-recharge/receipts/1/resolve-unpaid-refund", allowed: []string{"finance"}},
	}
}

func setupRechargeContainer(t *testing.T) *container.Container {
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
	cfg.Web.AdminPath = "/admin"
	c, err := container.NewContainer(cfg)
	require.NoError(t, err)
	return c
}

// TestRechargeRoutes 校验 10 个后台 method/path 组合的授权矩阵：
// 未授权主体拒绝、未授予该动作的角色拒绝、被授予角色放行。
func TestRechargeRoutes(t *testing.T) {
	c := setupRechargeContainer(t)
	require.NotNil(t, c.AuthzService)

	// 未登录 / 未分配角色：主体存在但无任何角色，应全部拒绝。
	anonymousAdmin := uint(1)
	require.NoError(t, c.AuthzService.SetAdminRoles(anonymousAdmin, nil))

	// 受限只读角色（无充值授权）：越权拒绝。
	limitedAdmin := uint(2)
	require.NoError(t, c.AuthzService.SetAdminRoles(limitedAdmin, []string{"readonly_auditor"}))

	for _, tc := range rechargeAdminCases() {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			// 未授权主体
			allow, err := c.AuthzService.EnforceAdmin(anonymousAdmin, tc.path, tc.method)
			require.NoError(t, err)
			require.False(t, allow, "anonymous should be denied %s %s", tc.method, tc.path)

			// 越权受限角色
			allow, err = c.AuthzService.EnforceAdmin(limitedAdmin, tc.path, tc.method)
			require.NoError(t, err)
			require.False(t, allow, "readonly_auditor should be denied %s %s", tc.method, tc.path)

			// 其他未授予角色一律拒绝
			for _, other := range []string{"support", "integration", "finance", "operations"} {
				granted := false
				for _, role := range tc.allowed {
					if role == other {
						granted = true
						break
					}
				}
				if granted {
					continue
				}
				otherAdmin := uint(3)
				require.NoError(t, c.AuthzService.SetAdminRoles(otherAdmin, []string{other}))
				allow, err = c.AuthzService.EnforceAdmin(otherAdmin, tc.path, tc.method)
				require.NoError(t, err)
				require.False(t, allow, "role %s should be denied %s %s", other, tc.method, tc.path)
			}

			// 被授予角色放行
			for _, role := range tc.allowed {
				roleAdmin := uint(4)
				require.NoError(t, c.AuthzService.SetAdminRoles(roleAdmin, []string{role}))
				allow, err = c.AuthzService.EnforceAdmin(roleAdmin, tc.path, tc.method)
				require.NoError(t, err)
				require.True(t, allow, "role %s should be allowed %s %s", role, tc.method, tc.path)
			}
		})
	}
}

// TestRechargeCSRFGuard 校验浏览器写入口缺 CSRF 令牌被拒，合法令牌放行，GET 豁免。
func TestRechargeCSRFGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "csrf-secret-with-32-bytes-long-key-value"
	router := gin.New()
	router.Use(middleware.RechargeCsrfMiddleware(secret))
	router.POST("/orders", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	router.GET("/plans", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	digest := "browser-digest-abc123"
	cookie := digest + "|v1"
	validToken := csrf.Issue(secret, digest)

	// 无 Cookie：403
	req := httptest.NewRequest(http.MethodPost, "/orders", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 有 Cookie 但缺令牌头：403
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 令牌不匹配：403
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	req.Header.Set(csrf.TokenHeader, "wrong-token")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 合法令牌：中间件放行
	req = httptest.NewRequest(http.MethodPost, "/orders", nil)
	req.AddCookie(&http.Cookie{Name: "gpt_recharge_access", Value: cookie})
	req.Header.Set(csrf.TokenHeader, validToken)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// GET 豁免（无 Cookie / 无令牌）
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
	require.True(t, cfg.CORS.WildcardWithCredentials())

	cfg.CORS.AllowedOrigins = []string{"https://example.com"}
	cfg.CORS.AllowCredentials = true
	require.False(t, cfg.CORS.WildcardWithCredentials())

	// 空来源列表回退为通配，同样拒绝。
	cfg.CORS.AllowedOrigins = nil
	cfg.CORS.AllowCredentials = true
	require.True(t, cfg.CORS.WildcardWithCredentials())

	cfg.CORS.AllowedOrigins = []string{""}
	require.True(t, cfg.CORS.WildcardWithCredentials())
}

// TestRechargeStartupValidation 校验装配期 fail-closed 校验：
// 缺密钥 / 密钥同源 / 缺商户配置 / 版本非法 / 缺验款能力均拒绝；未启用不装配。
func TestRechargeStartupValidation(t *testing.T) {
	base := &container.Container{Config: &config.Config{}}
	base.Config.GptRecharge.Enabled = true
	base.Config.GptRecharge.AESSecret = "aes-secret-0123456789abcdef0123456789"
	base.Config.GptRecharge.ContactIndexSecret = "index-secret-0123456789abcdef0123456789"
	base.Config.GptRecharge.RecoveryCodeSecret = "recovery-secret-0123456789abcdef0123"

	// 未启用：直接返回，不做校验
	disabled := &container.Container{Config: &config.Config{}}
	require.NoError(t, gptrechargebootstrap.Assemble(disabled))

	// 三把密钥同源：拒绝
	shared := &container.Container{Config: &config.Config{}}
	shared.Config.GptRecharge.Enabled = true
	shared.Config.GptRecharge.AESSecret = "same-secret-0123456789abcdef01234567"
	shared.Config.GptRecharge.ContactIndexSecret = "same-secret-0123456789abcdef01234567"
	shared.Config.GptRecharge.RecoveryCodeSecret = "same-secret-0123456789abcdef01234567"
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

var _ = context.Background
