// Package money provides the shared, database-safe monetary value object used
// across bounded contexts.
package money

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
)

// Amount stores monetary values at two-decimal precision.
type Amount struct {
	decimal.Decimal
}

// fixed2Pattern 限定金额文本为"非负整数或最多两位小数"：拒绝指数写法（1e2）、
// 负号、前导加号、超长小数（100.001）与千分位。金额在进入金额值对象之前一律先过它，
// 避免"字符串能解析成 decimal 但语义不合法"的输入被静默接受。
var fixed2Pattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,2})?$`)

// ErrAmountFormat 表示金额文本不符合定点两位小数口径。
var ErrAmountFormat = errors.New("money amount must be a non-negative decimal with at most two fraction digits")

// ParseFixed2 按定点两位小数口径解析金额文本；格式不合法返回 ErrAmountFormat。
// 这是全站金额入参的唯一入口，禁止各处自行用 decimal.NewFromString 直接解析外部输入。
func ParseFixed2(raw string) (Amount, error) {
	text := strings.TrimSpace(raw)
	if text == "" || !fixed2Pattern.MatchString(text) {
		return Amount{}, ErrAmountFormat
	}
	parsed, err := decimal.NewFromString(text)
	if err != nil {
		return Amount{}, ErrAmountFormat
	}
	return FromDecimal(parsed), nil
}

// IsValidFixed2 判断金额文本是否满足定点两位小数口径（不解析数值）。
func IsValidFixed2(raw string) bool {
	text := strings.TrimSpace(raw)
	return text != "" && fixed2Pattern.MatchString(text)
}

// FromDecimal creates an Amount rounded to two decimal places.
func FromDecimal(amount decimal.Decimal) Amount {
	return Amount{Decimal: amount.Round(2)}
}

// MarshalJSON emits a fixed two-decimal string to avoid floating-point loss.
func (m Amount) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.Decimal.Round(2).StringFixed(2))
}

// UnmarshalJSON accepts either a JSON string or a JSON number.
func (m *Amount) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		parsed, err := decimal.NewFromString(value)
		if err != nil {
			return err
		}
		m.Decimal = parsed.Round(2)
		return nil
	}
	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	m.Decimal = decimal.NewFromFloat(value).Round(2)
	return nil
}

// Value implements driver.Valuer.
func (m Amount) Value() (driver.Value, error) {
	return m.Decimal.Round(2).Value()
}

// Scan implements sql.Scanner.
func (m *Amount) Scan(value any) error {
	if err := m.Decimal.Scan(value); err != nil {
		return err
	}
	m.Decimal = m.Decimal.Round(2)
	return nil
}

// String returns a fixed two-decimal representation.
func (m Amount) String() string {
	return m.Decimal.Round(2).StringFixed(2)
}

// CalculatePaymentFeeRefundAmount 按累计退款比例分摊手续费，最终退款吸收尾差且不超过原手续费。
func CalculatePaymentFeeRefundAmount(
	paymentAmount, paymentFee, refundedPrincipalBefore, refundedFeeBefore, refundAmount decimal.Decimal,
) decimal.Decimal {
	paymentAmount = paymentAmount.Round(2)
	paymentFee = paymentFee.Round(2)
	refundedPrincipalBefore = refundedPrincipalBefore.Round(2)
	refundedFeeBefore = refundedFeeBefore.Round(2)
	refundAmount = refundAmount.Round(2)
	if paymentAmount.LessThanOrEqual(decimal.Zero) ||
		paymentFee.LessThanOrEqual(decimal.Zero) ||
		refundAmount.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero
	}

	if refundedPrincipalBefore.IsNegative() {
		refundedPrincipalBefore = decimal.Zero
	}
	if refundedFeeBefore.IsNegative() {
		refundedFeeBefore = decimal.Zero
	}
	if refundedPrincipalBefore.GreaterThan(paymentAmount) {
		refundedPrincipalBefore = paymentAmount
	}
	if refundedFeeBefore.GreaterThan(paymentFee) {
		refundedFeeBefore = paymentFee
	}

	cumulativePrincipal := refundedPrincipalBefore.Add(refundAmount)
	if cumulativePrincipal.GreaterThan(paymentAmount) {
		cumulativePrincipal = paymentAmount
	}
	targetRefundedFee := paymentFee.Mul(cumulativePrincipal).Div(paymentAmount).Round(2)
	if cumulativePrincipal.GreaterThanOrEqual(paymentAmount) {
		targetRefundedFee = paymentFee
	}

	current := targetRefundedFee.Sub(refundedFeeBefore).Round(2)
	if current.IsNegative() {
		return decimal.Zero
	}
	remaining := paymentFee.Sub(refundedFeeBefore).Round(2)
	if current.GreaterThan(remaining) {
		return remaining
	}
	return current
}
