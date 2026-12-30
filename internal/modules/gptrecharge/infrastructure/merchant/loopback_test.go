package merchant

import (
	"errors"
	"net/http"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// TestNewLoopbackClientAllowlist 锁定仅测试用途的本地明文 HTTP 客户端边界：
// 只接受 http://127.0.0.1:<port>/http://localhost:<port>（根路径或固定契约
// 前缀 /api/v1），其余一律按未配置拒绝。
// 生产构造器 NewClient 的 HTTPS 强制与超时/禁跳转行为必须保持不变。
func TestNewLoopbackClientAllowlist(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:8787",
		"http://127.0.0.1:8787/",
		"http://127.0.0.1:8787/api/v1",
		"http://127.0.0.1:8787/api/v1/",
		"http://localhost:8787",
		"http://localhost:8787/",
		"http://localhost:8787/api/v1",
	}
	for _, raw := range valid {
		t.Run("accept/"+raw, func(t *testing.T) {
			c, err := newLoopbackClient(Config{
				BaseURL:         raw,
				APIKey:          "test-mock-key",
				ContractVersion: "mock-contract-test-v1",
				Timeout:         7 * time.Second,
			})
			if err != nil {
				t.Fatalf("newLoopbackClient(%q) unexpected error: %v", raw, err)
			}
			if c == nil || c.baseURL == "" {
				t.Fatalf("client not built for %q", raw)
			}
			if c.contractVersion != "mock-contract-test-v1" {
				t.Fatalf("contract version not retained: %q", c.contractVersion)
			}
			if c.http.Timeout != 7*time.Second {
				t.Fatalf("timeout not applied: %s", c.http.Timeout)
			}
			if c.http.CheckRedirect == nil {
				t.Fatal("redirect guard must be retained")
			}
		})
	}

	invalid := []string{
		"https://127.0.0.1:8787",          // 本地明文例外不包含 HTTPS 回环
		"http://127.0.0.1",                // 必须显式端口（与 wrangler dev 一致）
		"http://127.0.0.1:8787/api",       // 仅允许固定契约前缀 /api/v1，其他路径仍拒绝
		"http://127.0.0.1:8787/api/v2",    // 错误的 API 版本前缀
		"http://127.0.0.1:8787/evil",      // 任意其他路径前缀
		"http://127.0.0.1:8787?x=1",       // 不允许 query
		"http://127.0.0.1.evil.test:8787", // 仿冒主机名
		"http://10.0.0.1:8787",            // 非回环内网地址
		"http://example.com:8787",         // 公网主机
		"http://[::1]:8787",               // 仅放行 IPv4 字面量与 localhost
		"http://user:pass@127.0.0.1:8787", // 不允许 userinfo
		"not a url",
		"",
	}
	for _, raw := range invalid {
		t.Run("reject/"+raw, func(t *testing.T) {
			_, err := newLoopbackClient(Config{
				BaseURL: raw,
				APIKey:  "test-mock-key",
			})
			if !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
				t.Fatalf("newLoopbackClient(%q) error = %v, want ErrMerchantNotConfigured", raw, err)
			}
		})
	}

	if _, err := newLoopbackClient(Config{
		BaseURL: "http://127.0.0.1:8787",
		APIKey:  "  ",
	}); !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
		t.Fatalf("empty API key must be rejected, got %v", err)
	}
}

// TestNewClientHTTPSRestriction 确认生产构造器仍然只接受 HTTPS；
// 即使显式打开 loopback 开关，也不会放行公网 HTTP 或仿冒回环主机。
func TestNewClientHTTPSRestriction(t *testing.T) {
	if _, err := NewClient(Config{
		BaseURL: "http://127.0.0.1:8787",
		APIKey:  "k",
	}); !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
		t.Fatalf("production NewClient must reject loopback HTTP, got %v", err)
	}

	if _, err := newClient(Config{
		BaseURL: "http://127.0.0.1:8787",
		APIKey:  "k",
	}, false); !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
		t.Fatalf("allowLoopbackHTTP=false must reject loopback HTTP, got %v", err)
	}

	c, err := newClient(Config{
		BaseURL: "http://127.0.0.1:8787/",
		APIKey:  "k",
	}, true)
	if err != nil {
		t.Fatalf("explicit loopback allowance failed: %v", err)
	}
	if c.baseURL != "http://127.0.0.1:8787" {
		t.Fatalf("trimmed baseURL = %q", c.baseURL)
	}

	// HTTPS 公网地址在两种开关下都可用。
	for _, allow := range []bool{false, true} {
		if _, err := newClient(Config{
			BaseURL: "https://merchant.example.test/",
			APIKey:  "k",
		}, allow); err != nil {
			t.Fatalf("https baseURL with allow=%v failed: %v", allow, err)
		}
	}

	// 注入的 HTTP 客户端仍被强制覆盖超时与禁跳转。
	injected := &http.Client{}
	c2, err := newClient(Config{
		BaseURL:    "https://merchant.example.test",
		APIKey:     "k",
		Timeout:    3 * time.Second,
		HTTPClient: injected,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c2.http.Timeout != 3*time.Second || c2.http.CheckRedirect == nil {
		t.Fatal("injected client constraints were not enforced")
	}
}
