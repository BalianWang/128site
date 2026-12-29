package integrationtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	emailverificationdomain "github.com/dujiao-next/internal/modules/identity/emailverification/domain"
	emailverificationstore "github.com/dujiao-next/internal/modules/identity/emailverification/infrastructure/gormstore"
	externalidentitydomain "github.com/dujiao-next/internal/modules/identity/externalidentity/domain"
	externalidentitystore "github.com/dujiao-next/internal/modules/identity/externalidentity/infrastructure/gormstore"
	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	userstore "github.com/dujiao-next/internal/modules/identity/user/infrastructure/gormstore"
	userauthapp "github.com/dujiao-next/internal/modules/identity/userauth/application"
	userauthgormstore "github.com/dujiao-next/internal/modules/identity/userauth/infrastructure/gormstore"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/mailbrand"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// ttlCapturingSender 记录发信时收到的 expireMinutes，用来证明"邮件里的分钟数 = 落库的到期时间"。
type ttlCapturingSender struct {
	calls         int
	expireMinutes int
}

func (s *ttlCapturingSender) SendVerifyCode(_, _, _, _ string, expireMinutes int, _ mailbrand.Brand) error {
	s.calls++
	s.expireMinutes = expireMinutes
	return nil
}

func newVerifyCodeTTLService(t *testing.T, sender userauthapp.VerificationEmailSender, expireMinutes int) (*userauthapp.Service, *gorm.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:user_auth_verify_code_ttl_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&userdomain.User{}, &externalidentitydomain.Identity{}, &emailverificationdomain.Code{}, &settingsstore.SettingRecord{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	cfg := &config.Config{
		App:     config.AppConfig{SecretKey: "test-app-secret-verify-ttl"},
		UserJWT: config.JWTConfig{SecretKey: "user-jwt-verify-ttl-secret", ExpireHours: 24},
		Email:   config.EmailConfig{Enabled: true, VerifyCode: config.VerifyCodeConfig{ExpireMinutes: expireMinutes}},
	}
	svc := userauthapp.NewService(
		cfg,
		userstore.New(db),
		externalidentitystore.New(db),
		emailverificationstore.New(db),
		settingsapp.NewService(settingsstore.New(db)),
		sender,
		nil,
	)
	svc.SetAuthUnitOfWork(userauthgormstore.New(db))
	return svc, db
}

// 配置的有效期必须同时决定「落库到期时间」和「邮件正文里的分钟数」，两者不许各算一次。
func TestSendVerifyCodePassesConfiguredTTLToEmailAndRecord(t *testing.T) {
	tests := []struct {
		name        string
		configured  int
		wantMinutes int
	}{
		{name: "configured 15 minutes", configured: 15, wantMinutes: 15},
		{name: "unset falls back to 10 minutes", configured: 0, wantMinutes: 10},
		{name: "negative falls back to 10 minutes", configured: -3, wantMinutes: 10},
	}
	for _, test := range tests {
		sender := &ttlCapturingSender{}
		svc, db := newVerifyCodeTTLService(t, sender, test.configured)

		before := time.Now()
		if err := svc.SendVerifyCode(context.Background(), "ttl-buyer@example.com", constants.VerifyPurposeRegister, constants.LocaleZhCN, ""); err != nil {
			t.Fatalf("%s: send verify code failed: %v", test.name, err)
		}
		after := time.Now()

		if sender.calls != 1 {
			t.Fatalf("%s: expected 1 email send, got %d", test.name, sender.calls)
		}
		if sender.expireMinutes != test.wantMinutes {
			t.Fatalf("%s: email got expireMinutes=%d, want %d", test.name, sender.expireMinutes, test.wantMinutes)
		}

		var record emailverificationdomain.Code
		if err := db.Where("email = ?", "ttl-buyer@example.com").First(&record).Error; err != nil {
			t.Fatalf("%s: read verify code record failed: %v", test.name, err)
		}
		ttl := record.ExpiresAt.Sub(record.SentAt)
		if ttl != time.Duration(test.wantMinutes)*time.Minute {
			t.Fatalf("%s: record ttl = %s, want %dm", test.name, ttl, test.wantMinutes)
		}
		if record.ExpiresAt.Before(before.Add(time.Duration(test.wantMinutes)*time.Minute)) ||
			record.ExpiresAt.After(after.Add(time.Duration(test.wantMinutes)*time.Minute)) {
			t.Fatalf("%s: record expires_at %s is outside [before+%dm, after+%dm]", test.name, record.ExpiresAt, test.wantMinutes, test.wantMinutes)
		}
		if int(ttl.Minutes()) != sender.expireMinutes {
			t.Fatalf("%s: email minutes %d != record minutes %d", test.name, sender.expireMinutes, int(ttl.Minutes()))
		}
	}
}

// 配置改成 20 分钟后，邮件与落库必须一起变——防止某处还留着写死的 10。
func TestSendVerifyCodeTTLFollowsRuntimeConfig(t *testing.T) {
	sender := &ttlCapturingSender{}
	svc, db := newVerifyCodeTTLService(t, sender, 20)
	if _, _, _, err := svc.Register("ttl-runtime@example.com", "secret123", "", "", true, false); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	// 找回密码只对已存在的邮箱发码，注册过程不计入本次断言
	sender.calls = 0
	sender.expireMinutes = 0
	if err := svc.SendVerifyCode(context.Background(), "ttl-runtime@example.com", constants.VerifyPurposeReset, constants.LocaleEnUS, ""); err != nil {
		t.Fatalf("send verify code failed: %v", err)
	}
	if sender.calls != 1 {
		t.Fatalf("expected 1 email send, got %d", sender.calls)
	}
	if sender.expireMinutes != 20 {
		t.Fatalf("email got expireMinutes=%d, want 20", sender.expireMinutes)
	}
	var record emailverificationdomain.Code
	if err := db.Where("email = ?", "ttl-runtime@example.com").First(&record).Error; err != nil {
		t.Fatalf("read verify code record failed: %v", err)
	}
	if got := record.ExpiresAt.Sub(record.SentAt); got != 20*time.Minute {
		t.Fatalf("record ttl = %s, want 20m", got)
	}
}
