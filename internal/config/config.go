package config

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/shared/passwordpolicy"

	viperpkg "github.com/spf13/viper"
)

// Config 应用配置结构
type Config struct {
	App          AppConfig          `mapstructure:"app"`
	Server       ServerConfig       `mapstructure:"server"`
	Log          LogConfig          `mapstructure:"log"`
	Database     DatabaseConfig     `mapstructure:"database"`
	JWT          JWTConfig          `mapstructure:"jwt"`
	UserJWT      JWTConfig          `mapstructure:"user_jwt"`
	Bootstrap    BootstrapConfig    `mapstructure:"bootstrap"`
	TelegramAuth TelegramAuthConfig `mapstructure:"telegram_auth"`
	GoogleAuth   GoogleAuthConfig   `mapstructure:"google_auth"`
	Redis        RedisConfig        `mapstructure:"redis"`
	Queue        QueueConfig        `mapstructure:"queue"`
	Upload       UploadConfig       `mapstructure:"upload"`
	CORS         CORSConfig         `mapstructure:"cors"`
	Security     SecurityConfig     `mapstructure:"security"`
	Email        EmailConfig        `mapstructure:"email"`
	Order        OrderConfig        `mapstructure:"order"`
	Captcha      CaptchaConfig      `mapstructure:"captcha"`
	Web          WebConfig          `mapstructure:"web"`
	Reseller     ResellerConfig     `mapstructure:"reseller"`
	GptRecharge  GptRechargeConfig  `mapstructure:"gpt_recharge"`
}

// GptRechargeConfig 订阅充值收款配置。默认停卖；密钥只引用服务端密钥源，不落明文。
// EpayVersion 固定本商户对接的易支付协议版本（ZPAY 仅 V1/MD5），不做自动探测/降级。
// 三把密钥相互独立、可分别轮换：AES 主密钥加密联系方式密文，联系索引 HMAC 派生
// 检索索引，找回码 HMAC 派生找回码摘要；三者同源或缺失时启动期拒绝开启充值。
type GptRechargeConfig struct {
	Enabled         bool   `mapstructure:"enabled"`
	ProductID       string `mapstructure:"product_id"`
	EpayChannelID   uint   `mapstructure:"epay_channel_id"`
	EpayVersion     string `mapstructure:"epay_version"`
	MerchantBaseURL string `mapstructure:"merchant_base_url"`
	MerchantAPIKey  string `mapstructure:"merchant_api_key"`
	// MerchantContractVersion 上游受托授权契约版本（供应商给出的契约标识）。
	// 只有显式声明了契约版本，授权能力才判定为就绪；空值一律视为"契约未提供"，
	// 销售闸门据此停售。默认空（fail-closed）。
	MerchantContractVersion string `mapstructure:"merchant_contract_version"`
	AESSecret               string `mapstructure:"aes_secret"`
	ContactIndexSecret      string `mapstructure:"contact_index_secret"`
	RecoveryCodeSecret      string `mapstructure:"recovery_code_secret"`
	// CardSecretKey / CardSecretFingerprintKey 是内部卡密专用的加密密钥与指纹密钥，
	// 与联系方式、找回码密钥以及卡密库分离：加密密钥随密文版本落库，指纹密钥独立轮换
	// 不破坏既有去重（设计 §卡密）。缺失时充值装配拒绝开售，导入内部卡一律拒绝。
	CardSecretKey            string `mapstructure:"card_secret_key"`
	CardSecretFingerprintKey string `mapstructure:"card_secret_fingerprint_key"`
	CardSecretKeyVersion     string `mapstructure:"card_secret_key_version"`
	CSRFSecret               string `mapstructure:"csrf_secret"`
	SubmitAllowed            bool   `mapstructure:"submit_allowed"`
	// AccountProbeBaseURL 账号订阅核验上游域名；缺省 https://chatgpt.com。
	AccountProbeBaseURL string `mapstructure:"account_probe_base_url"`
	// AccountProbeTimeout 核验单次请求超时（Go duration）；缺省 / 非法回落 2s。
	AccountProbeTimeout string `mapstructure:"account_probe_timeout"`
	// AccountProbeEnabledRaw 核验闸门开关；缺省 true，显式 false/0/off 才关闭。
	AccountProbeEnabledRaw string `mapstructure:"account_probe_enabled"`

	// TestSKUCode 内部测试套餐编码，固定为 MOCK001（与 gptrecharge 契约常量一致）；
	// 配置成其他值时测试通道不得就绪，fail-closed。
	TestSKUCode string `mapstructure:"test_sku_code"`
	// TestSKUAllowedAccountIDs 允许使用内部测试 SKU 的账号 ID 白名单；
	// 为空（或仅含空白项）时测试通道不得就绪，且下单一律拒绝。
	TestSKUAllowedAccountIDs []string `mapstructure:"test_sku_allowed_account_ids"`
	// TestSKUDailyOrderLimit 是 MOCK001 在 UTC+8 自然日内的新建订单总量上限
	// （全局口径，不按账号或租户拆分；账号白名单只决定谁能发起，不改变总量计数）。
	// 0 或负数按 0 处理（fail-closed：即使当日计数为 0，count>=0 仍拒绝）。
	TestSKUDailyOrderLimit int `mapstructure:"test_sku_daily_order_limit"`
	// MockMerchantEnabled 模拟商户通道总开关；默认 false，关闭时不发起任何 Mock 外呼。
	MockMerchantEnabled bool `mapstructure:"mock_merchant_enabled"`
	// MockMerchantBaseURL / MockMerchantAPIKey / MockMerchantContractVersion
	// 模拟商户的网关地址、凭据与契约版本；任一为空，或模拟客户端未就绪，
	// 测试通道都不得判定为就绪。
	MockMerchantBaseURL         string `mapstructure:"mock_merchant_base_url"`
	MockMerchantAPIKey          string `mapstructure:"mock_merchant_api_key"`
	MockMerchantContractVersion string `mapstructure:"mock_merchant_contract_version"`
}

// testChannelSKUCode 是配置层校验用的固定内部测试编码；与
// gptrecharge/contract.TestSKUCode 保持同一字面值（config 不反向依赖业务模块）。
const testChannelSKUCode = "MOCK001"

// AccountProbeTimeoutDuration 解析核验超时；缺省或非法回落 2s。
func (c GptRechargeConfig) AccountProbeTimeoutDuration() time.Duration {
	raw := strings.TrimSpace(c.AccountProbeTimeout)
	if raw == "" {
		return 2 * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return 2 * time.Second
}

// AccountProbeEnabled 核验闸门是否装配；配置全缺时默认为启用。
func (c GptRechargeConfig) AccountProbeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(c.AccountProbeEnabledRaw)) {
	case "false", "0", "off":
		return false
	}
	return true
}

// TestChannelConfigReady 判断内部测试通道（MOCK001 + 模拟商户）是否具备装配与下单条件。
// 除显式开关与模拟客户端就绪外，还要求：SKU 编码为固定值、模拟商户三件套非空、
// 账号白名单至少有一个有效 ID。全局日限额不在此校验——0 限额是合法的
// fail-closed 拒绝配置（配额计数在下单事务外执行）。
// 任何一项不满足都返回 false，调用方据此禁用测试通道且不影响真实四档。
func (c GptRechargeConfig) TestChannelConfigReady(mockClientReady bool) bool {
	if !c.MockMerchantEnabled || !mockClientReady {
		return false
	}
	if strings.ToUpper(strings.TrimSpace(c.TestSKUCode)) != testChannelSKUCode {
		return false
	}
	if strings.TrimSpace(c.MockMerchantBaseURL) == "" ||
		strings.TrimSpace(c.MockMerchantAPIKey) == "" ||
		strings.TrimSpace(c.MockMerchantContractVersion) == "" {
		return false
	}
	for _, accountID := range c.TestSKUAllowedAccountIDs {
		if strings.TrimSpace(accountID) != "" {
			return true
		}
	}
	return false
}

// CSRFTokenSecret 返回 CSRF 令牌签名密钥；未独立配置时回落到通用应用密钥。
// 回落仅为兼容既有部署，生产应在 gpt_recharge.csrf_secret 独立配置。
func (c GptRechargeConfig) CSRFTokenSecret(appSecret string) string {
	if secret := strings.TrimSpace(c.CSRFSecret); secret != "" {
		return secret
	}
	return strings.TrimSpace(appSecret)
}

// AppConfig 应用级配置
type AppConfig struct {
	SecretKey  string `mapstructure:"secret_key"`  // 通用加密密钥（AES-256，用于加密存储敏感信息）
	TOTPIssuer string `mapstructure:"totp_issuer"` // 2FA 验证器中显示的发行方名称（避免使用 & 等特殊字符，Google Authenticator 解析容错差）
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Host           string   `mapstructure:"host"`
	Port           string   `mapstructure:"port"`
	Mode           string   `mapstructure:"mode"` // debug / release
	TrustedProxies []string `mapstructure:"trusted_proxies"`
}

// ListenAddress 预检和实际监听共用同一地址格式，兼容裸 IPv6 和方括号 IPv6。
func (c ServerConfig) ListenAddress() (string, error) {
	host := c.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		addr, err := netip.ParseAddr(host[1 : len(host)-1])
		if err != nil || !addr.Is6() {
			return "", errors.New("server.host 的方括号内必须为 IPv6 地址")
		}
		host = addr.String()
	}
	if _, err := netip.ParseAddr(host); err != nil && strings.ContainsAny(host, ":/[]?#@% \t\r\n") {
		return "", errors.New("server.host 只填写监听主机或 IP，端口请填写 server.port")
	}
	if port, err := strconv.ParseUint(c.Port, 10, 16); err != nil || port == 0 {
		return "", errors.New("server.port 须为 1–65535")
	}
	return net.JoinHostPort(host, c.Port), nil
}

// LogConfig 日志配置
type LogConfig struct {
	Dir        string `mapstructure:"dir"`
	Filename   string `mapstructure:"filename"`
	MaxSizeMB  int    `mapstructure:"max_size_mb"`
	MaxBackups int    `mapstructure:"max_backups"`
	MaxAgeDays int    `mapstructure:"max_age_days"`
	Compress   bool   `mapstructure:"compress"`
}

// ToLoggerOptions 转换为 logger 配置
func (c LogConfig) ToLoggerOptions() logger.Options {
	return logger.Options{
		Dir:        c.Dir,
		Filename:   c.Filename,
		MaxSizeMB:  c.MaxSizeMB,
		MaxBackups: c.MaxBackups,
		MaxAgeDays: c.MaxAgeDays,
		Compress:   c.Compress,
	}
}

// DatabasePoolConfig 数据库连接池配置
type DatabasePoolConfig struct {
	MaxOpenConns           int `mapstructure:"max_open_conns"`
	MaxIdleConns           int `mapstructure:"max_idle_conns"`
	ConnMaxLifetimeSeconds int `mapstructure:"conn_max_lifetime_seconds"`
	ConnMaxIdleTimeSeconds int `mapstructure:"conn_max_idle_time_seconds"`
}

// DatabaseConfig 数据库配置
type DatabaseConfig struct {
	Driver string             `mapstructure:"driver"` // 数据库驱动（sqlite/postgres）
	DSN    string             `mapstructure:"dsn"`    // 数据库连接串
	Pool   DatabasePoolConfig `mapstructure:"pool"`
}

// JWTConfig JWT 配置
type JWTConfig struct {
	SecretKey             string `mapstructure:"secret"`
	ExpireHours           int    `mapstructure:"expire_hours"`
	RememberMeExpireHours int    `mapstructure:"remember_me_expire_hours"`
	// MaxSessionHours 限制会话的绝对生命周期（小时）。0 表示不限制。
	// 仅管理端滑动续期使用：单次 token 到期后可续期，但整段会话不会超过该时长。
	MaxSessionHours int `mapstructure:"max_session_hours"`
}

// BootstrapConfig 启动初始化配置
type BootstrapConfig struct {
	DefaultAdminUsername string `mapstructure:"default_admin_username"`
	DefaultAdminPassword string `mapstructure:"default_admin_password"`
}

// TelegramAuthConfig Telegram 登录配置
type TelegramAuthConfig struct {
	Enabled            bool   `mapstructure:"enabled"`
	BotUsername        string `mapstructure:"bot_username"`
	BotToken           string `mapstructure:"bot_token"`
	ClientSecret       string `mapstructure:"client_secret"`
	OIDCRedirectURI    string `mapstructure:"oidc_redirect_uri"`
	MiniAppURL         string `mapstructure:"mini_app_url"`
	LoginExpireSeconds int    `mapstructure:"login_expire_seconds"`
	ReplayTTLSeconds   int    `mapstructure:"replay_ttl_seconds"`
}

// GoogleAuthConfig Google Identity Services 登录配置。
type GoogleAuthConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	ClientID string `mapstructure:"client_id"`
}

// RedisConfig Redis 配置
type RedisConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
	Prefix   string `mapstructure:"prefix"`
}

// QueueConfig 异步队列配置
type QueueConfig struct {
	Enabled              bool           `mapstructure:"enabled"`
	Host                 string         `mapstructure:"host"`
	Port                 int            `mapstructure:"port"`
	Password             string         `mapstructure:"password"`
	DB                   int            `mapstructure:"db"`
	Concurrency          int            `mapstructure:"concurrency"`
	Queues               map[string]int `mapstructure:"queues"`
	UpstreamSyncInterval string         `mapstructure:"upstream_sync_interval"` // 上游库存同步间隔，如 "5m"、"10m"，默认 "5m"
}

// OrderConfig 订单配置
type OrderConfig struct {
	PaymentExpireMinutes int `mapstructure:"payment_expire_minutes"`
	MaxRefundDays        int `mapstructure:"max_refund_days"`
}

// EmailConfig 邮件服务配置
type EmailConfig struct {
	Enabled    bool             `mapstructure:"enabled"`
	Host       string           `mapstructure:"host"`
	Port       int              `mapstructure:"port"`
	Username   string           `mapstructure:"username"`
	Password   string           `mapstructure:"password"`
	From       string           `mapstructure:"from"`
	FromName   string           `mapstructure:"from_name"`
	UseTLS     bool             `mapstructure:"use_tls"`
	UseSSL     bool             `mapstructure:"use_ssl"`
	VerifyCode VerifyCodeConfig `mapstructure:"verify_code"`
}

// DefaultVerifyCodeExpireMinutes 邮箱验证码有效期兜底值（分钟）。
//
// 这是全站唯一的一个 10：发送落库、邮件正文、/public/config 与后台设置归一化都引用它，
// 任何一处需要兜底都必须用这个常量，不许再写字面量。
const DefaultVerifyCodeExpireMinutes = 10

// VerifyCodeConfig 邮箱验证码配置
type VerifyCodeConfig struct {
	ExpireMinutes       int `mapstructure:"expire_minutes"`
	SendIntervalSeconds int `mapstructure:"send_interval_seconds"`
	MaxAttempts         int `mapstructure:"max_attempts"`
	Length              int `mapstructure:"length"`
}

// CaptchaConfig 验证码配置
type CaptchaConfig struct {
	Provider  string                 `mapstructure:"provider"`
	Scenes    CaptchaSceneConfig     `mapstructure:"scenes"`
	Image     CaptchaImageConfig     `mapstructure:"image"`
	Turnstile CaptchaTurnstileConfig `mapstructure:"turnstile"`
}

// CaptchaSceneConfig 验证码场景开关
type CaptchaSceneConfig struct {
	Login            bool `mapstructure:"login"`
	RegisterSendCode bool `mapstructure:"register_send_code"`
	ResetSendCode    bool `mapstructure:"reset_send_code"`
	GuestCreateOrder bool `mapstructure:"guest_create_order"`
	GiftCardRedeem   bool `mapstructure:"gift_card_redeem"`
}

// CaptchaImageConfig 图片验证码配置
type CaptchaImageConfig struct {
	Length        int `mapstructure:"length"`
	Width         int `mapstructure:"width"`
	Height        int `mapstructure:"height"`
	NoiseCount    int `mapstructure:"noise_count"`
	ShowLine      int `mapstructure:"show_line"`
	ExpireSeconds int `mapstructure:"expire_seconds"`
	MaxStore      int `mapstructure:"max_store"`
}

// CaptchaTurnstileConfig Cloudflare Turnstile 配置
type CaptchaTurnstileConfig struct {
	SiteKey   string `mapstructure:"site_key"`
	SecretKey string `mapstructure:"secret_key"`
	VerifyURL string `mapstructure:"verify_url"`
	TimeoutMS int    `mapstructure:"timeout_ms"`
}

// UploadConfig 文件上传配置
type UploadConfig struct {
	MaxSize           int64    `mapstructure:"max_size"`
	AllowedTypes      []string `mapstructure:"allowed_types"`
	AllowedExtensions []string `mapstructure:"allowed_extensions"`
	MaxWidth          int      `mapstructure:"max_width"`
	MaxHeight         int      `mapstructure:"max_height"`
}

// CORSConfig 跨域配置
type CORSConfig struct {
	AllowedOrigins   []string `mapstructure:"allowed_origins"`
	AllowedMethods   []string `mapstructure:"allowed_methods"`
	AllowedHeaders   []string `mapstructure:"allowed_headers"`
	AllowCredentials bool     `mapstructure:"allow_credentials"`
	MaxAge           int      `mapstructure:"max_age"`
}

var (
	defaultCORSAllowedMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodPatch}
	defaultCORSAllowedHeaders = []string{
		"Content-Type",
		"Content-Length",
		"Accept-Encoding",
		"Authorization",
		"Cache-Control",
		"X-Requested-With",
		"X-CSRF-Token",
		"X-Lang",
	}
)

// DefaultCORSAllowedMethods 返回默认允许跨域方法（副本，避免调用方修改全局默认值）
func DefaultCORSAllowedMethods() []string {
	return append([]string(nil), defaultCORSAllowedMethods...)
}

// DefaultCORSAllowedHeaders 返回默认允许跨域请求头（副本，避免调用方修改全局默认值）
func DefaultCORSAllowedHeaders() []string {
	return append([]string(nil), defaultCORSAllowedHeaders...)
}

// Validate 校验显式跨域策略。空列表关闭跨域，禁止把它扩大为通配来源。
func (c CORSConfig) Validate() error {
	if len(c.AllowedOrigins) == 0 && c.AllowCredentials {
		return errors.New("cors.allow_credentials=true 需要明确的 cors.allowed_origins 白名单，同源部署请设置 allow_credentials: false")
	}
	for i, origin := range c.AllowedOrigins {
		if origin == "*" {
			if c.AllowCredentials || len(c.AllowedOrigins) != 1 {
				return errors.New("cors.allowed_origins 中的 * 只能单独使用且 cors.allow_credentials 必须为 false，携带凭据请改用明确来源")
			}
			continue
		}
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host || strings.ContainsAny(u.Host, "*%") || strings.HasSuffix(u.Host, ":") {
			return fmt.Errorf("cors.allowed_origins[%d] 需要明确来源，例如 https://shop.example.com，不能含路径、凭据或通配域名", i)
		}
		if port := u.Port(); port != "" {
			if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") || strings.HasPrefix(port, "0") {
				return fmt.Errorf("cors.allowed_origins[%d] 请省略默认端口，其他端口不能含前导零", i)
			}
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return fmt.Errorf("cors.allowed_origins[%d] 端口须为 1–65535", i)
			}
		}
	}
	return nil
}

func ValidateTrustedProxies(trustedProxies []string) error {
	for _, proxy := range trustedProxies {
		if net.ParseIP(proxy) != nil {
			continue
		}
		_, network, err := net.ParseCIDR(proxy)
		if err != nil {
			return errors.New("server.trusted_proxies 需要有效的 IP 或 CIDR")
		}
		if ones, _ := network.Mask.Size(); ones == 0 {
			return errors.New("server.trusted_proxies 不允许信任所有地址")
		}
	}
	return nil
}

// 充值三密钥校验错误。
const (
	ErrGptRechargeKeyMissing = "gpt_recharge: aes_secret / contact_index_secret / recovery_code_secret 均不得为空"
	ErrGptRechargeKeyShared  = "gpt_recharge: 三把密钥必须相互独立，不得同源复用"
	// ErrGptRechargeCardSecretKeyMissing 内部卡密密钥缺失。
	ErrGptRechargeCardSecretKeyMissing = "gpt_recharge: card_secret_key / card_secret_fingerprint_key 均不得为空"
	// ErrGptRechargeCardSecretKeyShared 内部卡密密钥与指纹密钥或联系方式密钥同源。
	ErrGptRechargeCardSecretKeyShared = "gpt_recharge: 内部卡密密钥必须与指纹密钥、联系方式密钥相互独立"
)

// ValidateRechargeSecrets 校验三把充值密钥非空且互不相同；同源或缺失返回错误。
func (c GptRechargeConfig) ValidateRechargeSecrets() string {
	aes := strings.TrimSpace(c.AESSecret)
	index := strings.TrimSpace(c.ContactIndexSecret)
	recovery := strings.TrimSpace(c.RecoveryCodeSecret)
	if aes == "" || index == "" || recovery == "" {
		return ErrGptRechargeKeyMissing
	}
	if aes == index || aes == recovery || index == recovery {
		return ErrGptRechargeKeyShared
	}
	return ""
}

// ValidateCardSecretKeys 校验内部卡密两把密钥非空且互不相同；返回错误文案，空表示通过。
func (c GptRechargeConfig) ValidateCardSecretKeys() string {
	encrypt := strings.TrimSpace(c.CardSecretKey)
	fingerprint := strings.TrimSpace(c.CardSecretFingerprintKey)
	if encrypt == "" || fingerprint == "" {
		return ErrGptRechargeCardSecretKeyMissing
	}
	if encrypt == fingerprint {
		return ErrGptRechargeCardSecretKeyShared
	}
	// 与联系方式、索引、找回码三把密钥逐一比对：任一复用都会让"分钥部署"名存实亡。
	others := []string{
		strings.TrimSpace(c.AESSecret),
		strings.TrimSpace(c.ContactIndexSecret),
		strings.TrimSpace(c.RecoveryCodeSecret),
	}
	for _, other := range others {
		if other == "" {
			continue
		}
		if encrypt == other || fingerprint == other {
			return ErrGptRechargeCardSecretKeyShared
		}
	}
	return ""
}

// SecurityConfig 安全配置
type SecurityConfig struct {
	LoginRateLimit    LoginRateLimitConfig    `mapstructure:"login_rate_limit"`
	AdminAPIRateLimit AdminAPIRateLimitConfig `mapstructure:"admin_api_rate_limit"`
	PasswordPolicy    PasswordPolicyConfig    `mapstructure:"password_policy"`
}

// AdminAPIRateLimitConfig limits machine requests by source IP and verified token.
type AdminAPIRateLimitConfig struct {
	WindowSeconds int `mapstructure:"window_seconds"`
	MaxRequests   int `mapstructure:"max_requests"`
}

// LoginRateLimitConfig 登录限流配置
type LoginRateLimitConfig struct {
	WindowSeconds int `mapstructure:"window_seconds"`
	MaxAttempts   int `mapstructure:"max_attempts"`
	BlockSeconds  int `mapstructure:"block_seconds"`
}

// PasswordPolicyConfig 密码策略配置
type PasswordPolicyConfig struct {
	MinLength      int  `mapstructure:"min_length"`
	RequireUpper   bool `mapstructure:"require_upper"`
	RequireLower   bool `mapstructure:"require_lower"`
	RequireNumber  bool `mapstructure:"require_number"`
	RequireSpecial bool `mapstructure:"require_special"`
}

// ValidationPolicy converts configuration into the shared identity policy.
func (p PasswordPolicyConfig) ValidationPolicy() passwordpolicy.Policy {
	return passwordpolicy.Policy{
		MinLength:      p.MinLength,
		RequireUpper:   p.RequireUpper,
		RequireLower:   p.RequireLower,
		RequireNumber:  p.RequireNumber,
		RequireSpecial: p.RequireSpecial,
	}
}

// WebConfig 仅在 fullstack 二进制模式下生效。
// 默认构建模式（无 -tags fullstack）下这些字段不被任何代码读取。
type WebConfig struct {
	// AdminPath 后台访问路径前缀，例如 "/admin" 或 "/dj-mgmt-7x9k2"。
	// 校验规则见 internal/web.ValidateAdminPath。
	AdminPath string `mapstructure:"admin_path"`
}

// ResellerConfig 分销商模式配置。
type ResellerConfig struct {
	Enabled              bool     `mapstructure:"enabled"`
	MainHosts            []string `mapstructure:"main_hosts"`
	TrustedForwardedHost bool     `mapstructure:"trusted_forwarded_host"`
	SubdomainBase        string   `mapstructure:"subdomain_base"`
	SelfApplyEnabled     bool     `mapstructure:"self_apply_enabled"`
	// SettlementConfirmDays 分销利润入账后转为可提现的确认天数（0 表示即时到账）。
	SettlementConfirmDays int `mapstructure:"settlement_confirm_days"`
}

// Load 为预检和启动使用相同的配置来源。显式路径必须能读取。
func Load(path string) (*Config, error) {
	viper := viperpkg.New()
	viper.SetConfigName("config")
	if path != "" {
		viper.SetConfigFile(path)
	}
	viper.SetConfigType("yaml")
	viper.AddConfigPath(".")     // 从当前目录查找
	viper.AddConfigPath("./")    // 备用路径
	viper.AddConfigPath("../")   // 如果从 cmd/server 运行
	viper.AddConfigPath("./etc") // etc 文件夹

	// 设置默认值（可选）
	viper.SetDefault("app.secret_key", "change-me-32-byte-secret-key!!")
	viper.SetDefault("app.totp_issuer", "128PLUS")
	viper.SetDefault("server.host", "0.0.0.0")
	viper.SetDefault("server.port", "8080")
	viper.SetDefault("server.mode", "debug")
	viper.SetDefault("server.trusted_proxies", []string{"127.0.0.1/32", "::1/128"})
	viper.SetDefault("log.dir", "")
	viper.SetDefault("log.filename", "app.log")
	viper.SetDefault("log.max_size_mb", 100)
	viper.SetDefault("log.max_backups", 7)
	viper.SetDefault("log.max_age_days", 30)
	viper.SetDefault("log.compress", true)
	viper.SetDefault("database.driver", "sqlite")
	viper.SetDefault("database.dsn", "./db/dujiao.db")
	viper.SetDefault("database.pool.max_open_conns", 1)
	viper.SetDefault("database.pool.max_idle_conns", 1)
	viper.SetDefault("database.pool.conn_max_lifetime_seconds", 0)
	viper.SetDefault("database.pool.conn_max_idle_time_seconds", 0)
	viper.SetDefault("jwt.secret", "change-me-in-production")
	viper.SetDefault("jwt.expire_hours", 24)
	viper.SetDefault("jwt.max_session_hours", 168)
	viper.SetDefault("user_jwt.secret", "user-change-me-in-production")
	viper.SetDefault("user_jwt.expire_hours", 24)
	viper.SetDefault("user_jwt.remember_me_expire_hours", 168)
	viper.SetDefault("bootstrap.default_admin_username", "")
	viper.SetDefault("bootstrap.default_admin_password", "")
	viper.SetDefault("telegram_auth.enabled", false)
	viper.SetDefault("telegram_auth.bot_username", "")
	viper.SetDefault("telegram_auth.bot_token", "")
	viper.SetDefault("telegram_auth.login_expire_seconds", 300)
	viper.SetDefault("telegram_auth.replay_ttl_seconds", 300)
	viper.SetDefault("google_auth.enabled", false)
	viper.SetDefault("google_auth.client_id", "")
	viper.SetDefault("redis.enabled", true)
	viper.SetDefault("redis.host", "127.0.0.1")
	viper.SetDefault("redis.port", 6379)
	viper.SetDefault("redis.password", "")
	viper.SetDefault("redis.db", 0)
	viper.SetDefault("redis.prefix", constants.RedisPrefixDefault)
	viper.SetDefault("queue.enabled", true)
	viper.SetDefault("queue.host", "127.0.0.1")
	viper.SetDefault("queue.port", 6379)
	viper.SetDefault("queue.password", "")
	viper.SetDefault("queue.db", 1)
	viper.SetDefault("queue.concurrency", 10)
	viper.SetDefault("queue.queues", map[string]int{
		"default":  10,
		"critical": 5,
	})
	viper.SetDefault("upload.max_size", 10485760)
	viper.SetDefault("upload.allowed_types", []string{
		"image/jpeg",
		"image/png",
		"image/gif",
		"image/webp",
	})
	viper.SetDefault("upload.allowed_extensions", []string{
		".jpg",
		".jpeg",
		".png",
		".gif",
		".webp",
	})
	viper.SetDefault("upload.max_width", 4096)
	viper.SetDefault("upload.max_height", 4096)
	viper.SetDefault("cors.allowed_origins", []string{})
	viper.SetDefault("cors.allowed_methods", DefaultCORSAllowedMethods())
	viper.SetDefault("cors.allowed_headers", DefaultCORSAllowedHeaders())
	viper.SetDefault("cors.allow_credentials", false)
	viper.SetDefault("cors.max_age", 600)
	viper.SetDefault("security.login_rate_limit.window_seconds", 300)
	viper.SetDefault("security.login_rate_limit.max_attempts", 5)
	viper.SetDefault("security.login_rate_limit.block_seconds", 900)
	viper.SetDefault("security.admin_api_rate_limit.window_seconds", 60)
	viper.SetDefault("security.admin_api_rate_limit.max_requests", 120)
	viper.SetDefault("security.password_policy.min_length", 8)
	viper.SetDefault("security.password_policy.require_upper", true)
	viper.SetDefault("security.password_policy.require_lower", true)
	viper.SetDefault("security.password_policy.require_number", true)
	viper.SetDefault("security.password_policy.require_special", false)
	viper.SetDefault("email.enabled", false)
	viper.SetDefault("email.host", "")
	viper.SetDefault("email.port", 587)
	viper.SetDefault("email.username", "")
	viper.SetDefault("email.password", "")
	viper.SetDefault("email.from", "")
	viper.SetDefault("email.from_name", "")
	viper.SetDefault("email.use_tls", true)
	viper.SetDefault("email.use_ssl", false)
	viper.SetDefault("email.verify_code.expire_minutes", DefaultVerifyCodeExpireMinutes)
	viper.SetDefault("email.verify_code.send_interval_seconds", 60)
	viper.SetDefault("email.verify_code.max_attempts", 5)
	viper.SetDefault("email.verify_code.length", 6)
	viper.SetDefault("order.payment_expire_minutes", 15)
	viper.SetDefault("order.max_refund_days", 30)
	viper.SetDefault("captcha.provider", "none")
	viper.SetDefault("captcha.scenes.login", false)
	viper.SetDefault("captcha.scenes.register_send_code", false)
	viper.SetDefault("captcha.scenes.reset_send_code", false)
	viper.SetDefault("captcha.scenes.guest_create_order", false)
	viper.SetDefault("captcha.scenes.gift_card_redeem", false)
	viper.SetDefault("captcha.image.length", 5)
	viper.SetDefault("captcha.image.width", 240)
	viper.SetDefault("captcha.image.height", 80)
	viper.SetDefault("captcha.image.noise_count", 2)
	viper.SetDefault("captcha.image.show_line", 2)
	viper.SetDefault("captcha.image.expire_seconds", 300)
	viper.SetDefault("captcha.image.max_store", 10240)
	viper.SetDefault("captcha.turnstile.site_key", "")
	viper.SetDefault("captcha.turnstile.secret_key", "")
	viper.SetDefault("captcha.turnstile.verify_url", "https://challenges.cloudflare.com/turnstile/v0/siteverify")
	viper.SetDefault("captcha.turnstile.timeout_ms", 2000)
	viper.SetDefault("web.admin_path", "/admin")
	viper.SetDefault("gpt_recharge.enabled", false)
	viper.SetDefault("gpt_recharge.product_id", "")
	viper.SetDefault("gpt_recharge.epay_channel_id", 0)
	viper.SetDefault("gpt_recharge.epay_version", "v1")
	viper.SetDefault("gpt_recharge.merchant_base_url", "")
	viper.SetDefault("gpt_recharge.merchant_api_key", "")
	viper.SetDefault("gpt_recharge.merchant_contract_version", "")
	viper.SetDefault("gpt_recharge.card_secret_key", "")
	viper.SetDefault("gpt_recharge.card_secret_fingerprint_key", "")
	viper.SetDefault("gpt_recharge.card_secret_key_version", "v1")
	viper.SetDefault("gpt_recharge.aes_secret", "")
	viper.SetDefault("gpt_recharge.contact_index_secret", "")
	viper.SetDefault("gpt_recharge.recovery_code_secret", "")
	viper.SetDefault("gpt_recharge.csrf_secret", "")
	viper.SetDefault("gpt_recharge.submit_allowed", false)
	// 账号核验：缺省上游域名、2s 超时、默认启用（显式 false/0/off 才关闭）。
	viper.SetDefault("gpt_recharge.account_probe_base_url", "https://chatgpt.com")
	viper.SetDefault("gpt_recharge.account_probe_timeout", "2s")
	viper.SetDefault("gpt_recharge.account_probe_enabled", "true")
	// 内部测试通道：默认关闭、白名单为空、全局日限额 0（fail-closed）；
	// SKU 编码为固定 MOCK001，模拟商户凭据缺省为空。
	viper.SetDefault("gpt_recharge.test_sku_code", testChannelSKUCode)
	viper.SetDefault("gpt_recharge.test_sku_allowed_account_ids", []string{})
	viper.SetDefault("gpt_recharge.test_sku_daily_order_limit", 0)
	viper.SetDefault("gpt_recharge.mock_merchant_enabled", false)
	viper.SetDefault("gpt_recharge.mock_merchant_base_url", "")
	viper.SetDefault("gpt_recharge.mock_merchant_api_key", "")
	viper.SetDefault("gpt_recharge.mock_merchant_contract_version", "")
	viper.SetDefault("reseller.enabled", false)
	viper.SetDefault("reseller.main_hosts", []string{"localhost", "127.0.0.1", "::1"})
	viper.SetDefault("reseller.trusted_forwarded_host", false)
	viper.SetDefault("reseller.subdomain_base", "")
	viper.SetDefault("reseller.self_apply_enabled", true)
	viper.SetDefault("reseller.settlement_confirm_days", 7)

	// 环境变量支持
	viper.AutomaticEnv()                                   // 自动读取环境变量
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_")) // 将 . 替换为 _ (例如 server.port -> SERVER_PORT)

	if err := viper.ReadInConfig(); err != nil {
		var missing viperpkg.ConfigFileNotFoundError
		if path != "" || !errors.As(err, &missing) {
			return nil, errors.New("无法读取配置，请检查配置文件路径、权限及 YAML 语法")
		}
	}
	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, errors.New("配置解析失败，请检查配置字段类型及环境变量格式")
	}
	return &cfg, nil
}
