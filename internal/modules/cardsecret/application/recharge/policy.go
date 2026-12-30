package recharge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/dujiao-next/internal/crypto"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
)

// Purpose 标识充值专用内部卡密；常量定义在 domain，应用层与基础设施共用。
const Purpose = cardsecretdomain.PurposeRecharge

// skuPrefixes 套餐标识到保留前缀的固定映射。MOCK001 是内部测试 SKU，
// 与真实四档共用导入策略但前缀独立，不改变真实套餐的任何映射。
var skuPrefixes = map[string]string{
	"PLUS":    "PLUS-",
	"PRO5":    "PRO5-",
	"PRO20":   "PRO20-",
	"PRO50":   "PRO50-",
	"MOCK001": "MOCK001-",
}

// reservedPrefixes 普通入口必须拒绝的保留前缀。
var reservedPrefixes = []string{"PLUS-", "PRO5-", "PRO20-", "PRO50-", "MOCK001-"}

var (
	ErrInvalidSecret      = errors.New("recharge secret invalid")
	ErrSKUProductMismatch = errors.New("recharge sku does not belong to product")
	ErrSKUInactive        = errors.New("recharge sku is inactive")
	ErrSKUCodeUnsupported = errors.New("recharge sku code unsupported")
	ErrPrefixMismatch     = errors.New("recharge secret prefix mismatch")
)

// Policy 持有充值卡密独立的加密与指纹密钥，与应用主密钥及普通库存分离。
// 加密密钥可轮换；指纹密钥独立于加密密钥，轮换加密密钥不破坏既有去重。
type Policy struct {
	encryptKey     []byte
	fingerprintKey []byte
	keyVersion     string
}

// NewPolicy 由服务端密钥源构造策略；密钥版本随密文落库。
func NewPolicy(encryptSecret, fingerprintSecret, keyVersion string) *Policy {
	version := strings.TrimSpace(keyVersion)
	if version == "" {
		version = "v1"
	}
	return &Policy{
		encryptKey:     crypto.DeriveKey(encryptSecret),
		fingerprintKey: crypto.DeriveKey(fingerprintSecret),
		keyVersion:     version,
	}
}

// KeyVersion 返回当前加密密钥版本。
func (p *Policy) KeyVersion() string {
	return p.keyVersion
}

// NormalizePlaintext 去除外层空白，保留码体本身。
func NormalizePlaintext(secret string) string {
	return strings.TrimSpace(secret)
}

// ReservedPrefix 判断码体是否属于充值保留前缀，返回命中的前缀。
func ReservedPrefix(plain string) (string, bool) {
	normalized := NormalizePlaintext(plain)
	for _, prefix := range reservedPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return prefix, true
		}
	}
	return "", false
}

// PrefixForCode 返回 SKU 编码对应的保留前缀。
func PrefixForCode(code string) (string, bool) {
	prefix, ok := skuPrefixes[strings.ToUpper(strings.TrimSpace(code))]
	return prefix, ok
}

// Validate 核对启用 SKU、所属商品 ID、前缀与 SKUCode，返回标准化码体。
// 用途在导入时确定且不可变；跨商品同名 SKU 由 ProductID 比对拒绝。
func (p *Policy) Validate(productID uint, sku productdomain.ProductSKU, plaintext string) (string, error) {
	normalized := NormalizePlaintext(plaintext)
	if normalized == "" {
		return "", ErrInvalidSecret
	}
	if sku.ID == 0 || sku.ProductID != productID {
		return "", ErrSKUProductMismatch
	}
	if !sku.IsActive {
		return "", ErrSKUInactive
	}
	wantPrefix, ok := PrefixForCode(sku.SKUCode)
	if !ok {
		return "", ErrSKUCodeUnsupported
	}
	if !strings.HasPrefix(normalized, wantPrefix) {
		return "", ErrPrefixMismatch
	}
	return normalized, nil
}

// Fingerprint 计算标准化码体的带密钥指纹（HMAC-SHA256，hex）。
func (p *Policy) Fingerprint(normalized string) string {
	mac := hmac.New(sha256.New, p.fingerprintKey)
	mac.Write([]byte(normalized))
	return hex.EncodeToString(mac.Sum(nil))
}

// Seal 认证加密原值，返回 hex 密文。
func (p *Policy) Seal(normalized string) (string, error) {
	return crypto.Encrypt(p.encryptKey, normalized)
}

// Open 解密密文；仅允许在提交边界（履约交付）调用。
func (p *Policy) Open(ciphertext string) (string, error) {
	return crypto.Decrypt(p.encryptKey, ciphertext)
}
