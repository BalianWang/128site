package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/config"
)

var bannerANSIPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// bannerLinks 提取横幅里的链接，剥掉 ANSI 颜色码并按空白切分。
// 断言链接本身而非"标签 + 对齐空白"的整行字面量，横幅排版微调就不会连带弄红 CI。
func bannerLinks(banner string) []string {
	var links []string
	for _, field := range strings.Fields(bannerANSIPattern.ReplaceAllString(banner, "")) {
		if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
			links = append(links, field)
		}
	}
	return links
}

func TestWriteStartupBannerOmitsRetiredFrontendRepositories(t *testing.T) {
	var output strings.Builder
	writeStartupBanner(&output)

	banner := output.String()
	for _, removed := range []string{
		"https://github.com/dujiao-next/user",
		"https://github.com/dujiao-next/admin",
	} {
		if strings.Contains(banner, removed) {
			t.Errorf("startup banner still contains retired repository: %s", removed)
		}
	}

	// 用整 token 相等比较：组织地址是主仓地址的前缀，子串匹配挡不住"只剩主仓"的退化。
	links := bannerLinks(banner)
	for _, retained := range []string{
		"https://github.com/dujiao-next",
		"https://github.com/dujiao-next/dujiao-next",
		"https://dujiao-next.com",
	} {
		if !slices.Contains(links, retained) {
			t.Errorf("startup banner is missing retained repository: %s (got %v)", retained, links)
		}
	}
}

func TestWeakRuntimeSecretNamesCoversEveryRootSecret(t *testing.T) {
	cfg := &config.Config{
		App:     config.AppConfig{SecretKey: "change-me-32-byte-secret-key!!"},
		JWT:     config.JWTConfig{SecretKey: "your-secret-key-change-in-production-please"},
		UserJWT: config.JWTConfig{SecretKey: "user-change-me-in-production"},
	}

	want := []string{"app.secret_key", "jwt.secret", "user_jwt.secret"}
	if got := weakRuntimeSecretNames(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("weak runtime secrets want %v got %v", want, got)
	}
}

func TestWeakRuntimeSecretNamesAcceptsStrongIndependentSecrets(t *testing.T) {
	cfg := &config.Config{
		App:     config.AppConfig{SecretKey: "2f8d164772cd4bbcaef8fa4ad19a2a26f7a15505"},
		JWT:     config.JWTConfig{SecretKey: "dd914407e55c4528a393fe522215c18f5fc8687b"},
		UserJWT: config.JWTConfig{SecretKey: "ca36df49b49446d2a9b2cac7f035d11574575b53"},
	}

	if got := weakRuntimeSecretNames(cfg); len(got) != 0 {
		t.Fatalf("strong runtime secrets reported as weak: %v", got)
	}
}

func TestWeakRuntimeSecretNamesRejectsReusedStrongSecrets(t *testing.T) {
	shared := "2f8d164772cd4bbcaef8fa4ad19a2a26f7a15505"
	cfg := &config.Config{
		App:     config.AppConfig{SecretKey: shared},
		JWT:     config.JWTConfig{SecretKey: shared},
		UserJWT: config.JWTConfig{SecretKey: "ca36df49b49446d2a9b2cac7f035d11574575b53"},
	}

	want := []string{"app.secret_key", "jwt.secret"}
	if got := weakRuntimeSecretNames(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("reused runtime secrets want %v got %v", want, got)
	}
}

func TestUnsafeBootstrapAdminPasswordRejectsDefaultsAndPolicyViolations(t *testing.T) {
	cfg := &config.Config{Security: config.SecurityConfig{PasswordPolicy: config.PasswordPolicyConfig{
		MinLength:     10,
		RequireUpper:  true,
		RequireLower:  true,
		RequireNumber: true,
	}}}

	for _, password := range []string{"admin123", "alllowercase1", "NOLOWERCASE1", "NoNumberHere"} {
		if !unsafeBootstrapAdminPassword(cfg, password) {
			t.Errorf("expected bootstrap password %q to be rejected", password)
		}
	}
	if unsafeBootstrapAdminPassword(cfg, "StrongBootstrap123") {
		t.Fatal("expected strong bootstrap password to be accepted")
	}
	if unsafeBootstrapAdminPassword(cfg, "") {
		t.Fatal("empty bootstrap password should keep the skip-initialization behavior")
	}
}

func TestConfigurationPreflight(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("APP_SECRET_KEY", strings.Repeat("a", 48))
	t.Setenv("JWT_SECRET", strings.Repeat("b", 48))
	t.Setenv("USER_JWT_SECRET", strings.Repeat("c", 48))
	t.Setenv("CORS_ALLOWED_ORIGINS", "")
	t.Setenv("CORS_ALLOW_CREDENTIALS", "")
	write := func(name, body string) string {
		file := filepath.Join(root, name)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	write("config.yml", "cors: {allowed_origins: ['*'], allow_credentials: true}")
	if _, err := loadValidatedConfig("", "all"); err == nil || !strings.Contains(err.Error(), "cors.") {
		t.Fatalf("unsafe default file accepted: %v", err)
	}
	for _, test := range []struct {
		name, body string
		ok         bool
	}{
		{"same-origin", "server: {mode: release}", true},
		{"cors-disabled", "cors: {allowed_origins: []}", true},
		{"exact", "cors: {allowed_origins: ['https://shop.example:8443'], allow_credentials: true}", true},
		{"wildcard", "cors: {allowed_origins: ['*']}", true},
		{"bad-origin", "cors: {allowed_origins: ['https://shop.example/path']}", false},
		{"malformed", "app: [private-value", false},
		{"bad-host", "server: {host: '127.0.0.1:8080'}", false},
		{"bad-url", "server: {host: 'https://example.com'}", false},
		{"ipv6", "server: {host: '::1'}", true},
		{"bad-proxy", "server: {trusted_proxies: ['0.0.0.0/0']}", false},
		{"incomplete-recharge", "gpt_recharge: {enabled: true}", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := loadValidatedConfig(write(test.name+".yml", test.body), "all")
			if (err == nil) != test.ok {
				t.Fatalf("valid=%v err=%v", test.ok, err)
			}
			if err != nil && strings.Contains(err.Error(), "private-value") {
				t.Fatal("leaked input")
			}
			if test.name == "same-origin" && (len(cfg.CORS.AllowedOrigins) > 0 || cfg.CORS.AllowCredentials) {
				t.Fatal("CORS on by default")
			}
		})
	}
	if _, err := loadValidatedConfig("missing.yml", "all"); err == nil {
		t.Fatal("missing explicit file accepted")
	}
	apiOnly := write("api.yml", "queue: {enabled: false}")
	if _, err := loadValidatedConfig(apiOnly, "all"); err == nil {
		t.Fatal("all accepted disabled queue")
	}
	if _, err := loadValidatedConfig(apiOnly, "api"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CORS_ALLOW_CREDENTIALS", "true")
	if _, err := loadValidatedConfig("wildcard.yml", "all"); err == nil {
		t.Fatal("ignored environment override")
	}
}

func TestPreflightEnvironmentOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, key := range []string{"APP_SECRET_KEY", "JWT_SECRET", "USER_JWT_SECRET", "GPT_RECHARGE_AES_SECRET", "GPT_RECHARGE_CONTACT_INDEX_SECRET", "GPT_RECHARGE_RECOVERY_CODE_SECRET", "GPT_RECHARGE_CARD_SECRET_KEY", "GPT_RECHARGE_CARD_SECRET_FINGERPRINT_KEY", "GPT_RECHARGE_MERCHANT_API_KEY"} {
		t.Setenv(key, strings.Repeat(key, 5))
	}
	t.Setenv("GPT_RECHARGE_ENABLED", "true")
	t.Setenv("GPT_RECHARGE_PRODUCT_ID", "1")
	t.Setenv("GPT_RECHARGE_MERCHANT_BASE_URL", "https://merchant.example")
	t.Setenv("GPT_RECHARGE_CARD_SECRET_KEY_VERSION", "v2")
	cfg, err := loadValidatedConfig("", "api")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GptRecharge.CardSecretKeyVersion != "v2" {
		t.Fatal("card key version ignored")
	}
	t.Setenv("GPT_RECHARGE_ENABLED", "false")
	t.Setenv("GPT_RECHARGE_MERCHANT_BASE_URL", "http://merchant.example")
	if _, err := loadValidatedConfig("", "api"); err == nil {
		t.Fatal("invalid configured merchant accepted")
	}
}
