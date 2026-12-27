package service

import (
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
)

// NativeUsdtAmounts is the exact, frozen amount plan for one native_usdt
// order. Every monetary value is carried as a decimal string plus the integer
// minimal-unit value used for chain matching; no float ever decides the
// payable quantity.
type NativeUsdtAmounts struct {
	Currency         string
	BaseAmount       string // fiat amount charged before fee (order.Amount base)
	PayAmount        string // fiat payable after fee (order.PayAmount)
	CreditBaseAmount string // balance credited base before multiplier
	ExpectedCredit   string // balance credited after multiplier (order.Amount)
	QuoteCNYPerUSDT  string // cny_per_usdt direction from the quote
	USDTPerCNY       string // reciprocal, when the quote is CNY/USDT
	BaseUSDT         string // payable without tail (decimal)
	BaseRawUnits     string // payable without tail in minimal units (integer string)
	PayableUSDT      string // final payable after tail (decimal)
	PayableRawUnits  string // final payable in minimal units (integer string)
	TailRawUnits     string // payable - base, minimal units
	TailSteps        int    // number of steps added
	StepUSDT         string
	AssetDecimals    int
	QuoteSource      string
	QuoteTradeType   string
	QuoteFetchedAt   string
	QuoteExpiresAt   string
}

// parseNativeUsdtStep parses a decimal step string and rejects anything that
// cannot be represented exactly as a positive decimal with <= 18 fraction
// digits.
func parseNativeUsdtStep(step string) (decimal.Decimal, error) {
	trimmed := strings.TrimSpace(step)
	if trimmed == "" {
		trimmed = defaultNativeUsdtStep
	}
	if strings.ContainsAny(trimmed, "eE+- \t\r\n") {
		return decimal.Decimal{}, fmt.Errorf("step must be a plain decimal")
	}
	value, err := decimal.NewFromString(trimmed)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("step is not a decimal")
	}
	if !value.IsPositive() {
		return decimal.Decimal{}, fmt.Errorf("step must be positive")
	}
	if -value.Exponent() > 18 {
		return decimal.Decimal{}, fmt.Errorf("step precision exceeds 18 decimals")
	}
	return value, nil
}

// decimalToRawUnits converts a decimal token amount to integer minimal units
// for the given decimals. It refuses values that cannot be expressed exactly
// (extra fraction digits) instead of rounding.
func decimalToRawUnits(amount decimal.Decimal, decimals int) (decimal.Decimal, error) {
	if decimals < 0 || decimals > 18 {
		return decimal.Decimal{}, fmt.Errorf("asset decimals %d out of range", decimals)
	}
	scaled := amount.Shift(int32(decimals))
	if !scaled.IsInteger() {
		return decimal.Decimal{}, fmt.Errorf("amount cannot be represented exactly at %d decimals", decimals)
	}
	if !scaled.IsPositive() {
		return decimal.Decimal{}, fmt.Errorf("amount must be positive")
	}
	return scaled, nil
}

// rawUnitsToDecimal converts integer minimal units back to a token decimal.
func rawUnitsToDecimal(raw decimal.Decimal, decimals int) decimal.Decimal {
	return raw.Shift(-int32(decimals))
}

// floorNativeUsdtRawUnits returns floor(numerator / denominator) as an exact
// integer decimal and proves the result with the bracket check
// raw*denominator <= numerator < (raw+1)*denominator.
//
// The quotient is computed on exact big.Rat values rather than through
// decimal.Div, whose DivisionPrecision (16 digits) truncation can land one
// raw unit off when shifted to 18 decimals (a live 6.63 quote would turn a
// 1.000000 USDT payable into 0.999999... and floor to 999999). The bracket
// check is the guard: if it ever fails the caller gets an error and no
// amount is charged.
func floorNativeUsdtRawUnits(numerator, denominator decimal.Decimal) (decimal.Decimal, error) {
	if !denominator.IsPositive() {
		return decimal.Decimal{}, fmt.Errorf("divisor must be positive")
	}
	if numerator.IsNegative() {
		return decimal.Decimal{}, fmt.Errorf("numerator must be non-negative")
	}
	quotient := new(big.Rat).Quo(numerator.Rat(), denominator.Rat())
	raw := decimal.NewFromBigInt(new(big.Int).Quo(quotient.Num(), quotient.Denom()), 0)
	lower := raw.Mul(denominator)
	upper := raw.Add(decimal.NewFromInt(1)).Mul(denominator)
	if lower.GreaterThan(numerator) || !upper.GreaterThan(numerator) {
		return decimal.Decimal{}, fmt.Errorf("floor of %s / %s did not verify: raw=%s",
			numerator.String(), denominator.String(), raw.String())
	}
	return raw, nil
}

// calculateNativeUsdtAmounts builds the frozen amount plan for a native USDT
// order from exact inputs.
//
// Direction rules:
//   - when the quote is CNY/USDT (cny_per_usdt > 0): usdt = fiat / cny_per_usdt
//   - when the quote is USDT/CNY (usdt_per_cny > 0): usdt = fiat * usdt_per_cny
//
// The fiat payable is the same country-currency amount the balance order
// already computes; the credit is independent of the USDT tail.
func calculateNativeUsdtAmounts(input nativeUsdtAmountInput) (*NativeUsdtAmounts, error) {
	step, err := parseNativeUsdtStep(input.Step)
	if err != nil {
		return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_STEP", "native usdt step is invalid")
	}
	if input.MaxTailSteps < 0 {
		return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_MAX_TAIL_STEPS", "max tail steps must be non-negative")
	}
	if input.AssetDecimals < 0 || input.AssetDecimals > 18 {
		return nil, infraerrors.BadRequest("INVALID_USDT_DECIMALS", "asset decimals out of range")
	}

	// Fiat money uses the currency's minor units exactly; reuse the existing
	// rule (fee rounds up to the currency's smallest payable unit).
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))
	if currency == "" {
		currency = payment.DefaultPaymentCurrency
	}
	if input.PayAmountFiat == "" {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "pay amount is required")
	}
	fiatPay, err := decimal.NewFromString(input.PayAmountFiat)
	if err != nil || !fiatPay.IsPositive() {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "pay amount must be positive")
	}
	if fiatPay.Exponent() < -int32(payment.CurrencyMaxFractionDigits(currency)) {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "pay amount exceeds currency precision")
	}
	creditBase, err := decimal.NewFromString(input.CreditBaseAmount)
	if err != nil || creditBase.IsNegative() {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "credit base amount is invalid")
	}
	expectedCredit, err := decimal.NewFromString(input.ExpectedCredit)
	if err != nil || !expectedCredit.IsPositive() {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "expected credit is invalid")
	}
	if expectedCredit.Exponent() < -2 {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "expected credit exceeds balance precision")
	}

	cnyPerUSDTRaw := strings.TrimSpace(input.CNYPerUSDT)
	usdtPerCNYRaw := strings.TrimSpace(input.USDTPerCNY)
	if (cnyPerUSDTRaw == "") == (usdtPerCNYRaw == "") {
		return nil, infraerrors.BadRequest("INVALID_QUOTE", "exactly one quote direction is required")
	}
	quoteSource := strings.TrimSpace(input.QuoteSource)
	if quoteSource == "" {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}

	// The payable base is rounded DOWN to the asset's minimal unit. A quote
	// whose division has infinitely many digits (6.63 = 3*13*17) is a normal
	// market quote, not an error: every fiat amount has a well defined floor.
	// Only a base that floors to zero is refused.
	scaledFiat := fiatPay.Shift(int32(input.AssetDecimals))
	var baseRaw decimal.Decimal
	switch {
	case cnyPerUSDTRaw != "":
		cnyPerUSDT, parseErr := decimal.NewFromString(cnyPerUSDTRaw)
		if parseErr != nil || !cnyPerUSDT.IsPositive() {
			return nil, infraerrors.BadRequest("INVALID_QUOTE", "cny_per_usdt must be positive")
		}
		baseRaw, err = floorNativeUsdtRawUnits(scaledFiat, cnyPerUSDT)
		if err != nil {
			return nil, infraerrors.InternalServer("NATIVE_USDT_AMOUNT_INVARIANT",
				"payable USDT floor could not be verified").
				WithCause(err).
				WithMetadata(map[string]string{
					"cny_per_usdt": cnyPerUSDT.String(),
					"pay_amount":   fiatPay.String(),
				})
		}
	case usdtPerCNYRaw != "":
		usdtPerCNY, parseErr := decimal.NewFromString(usdtPerCNYRaw)
		if parseErr != nil || !usdtPerCNY.IsPositive() {
			return nil, infraerrors.BadRequest("INVALID_QUOTE", "usdt_per_cny must be positive")
		}
		baseRaw = scaledFiat.Mul(usdtPerCNY).Floor()
	}
	if !baseRaw.IsPositive() {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "payable USDT rounds down to zero at the asset precision")
	}
	stepRaw, err := decimalToRawUnits(step, input.AssetDecimals)
	if err != nil {
		return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_STEP", "step cannot be represented exactly at the asset precision")
	}
	if stepRaw.LessThanOrEqual(decimal.Zero) {
		return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_STEP", "step must be positive")
	}

	result := &NativeUsdtAmounts{
		Currency:         currency,
		CreditBaseAmount: creditBase.StringFixed(2),
		ExpectedCredit:   expectedCredit.StringFixed(2),
		BaseUSDT:         rawUnitsToDecimal(baseRaw, input.AssetDecimals).String(),
		BaseRawUnits:     baseRaw.String(),
		StepUSDT:         step.String(),
		AssetDecimals:    input.AssetDecimals,
		QuoteSource:      quoteSource,
		QuoteTradeType:   strings.TrimSpace(input.QuoteTradeType),
		QuoteFetchedAt:   strings.TrimSpace(input.QuoteFetchedAt),
		QuoteExpiresAt:   strings.TrimSpace(input.QuoteExpiresAt),
	}
	if input.BaseAmountFiat != "" {
		base, parseErr := decimal.NewFromString(input.BaseAmountFiat)
		if parseErr != nil || !base.IsPositive() {
			return nil, infraerrors.BadRequest("INVALID_AMOUNT", "base amount is invalid")
		}
		result.BaseAmount = base.StringFixed(2)
	} else {
		result.BaseAmount = fiatPay.StringFixed(2)
	}
	result.PayAmount = fiatPay.StringFixed(2)
	if cnyPerUSDTRaw != "" {
		result.QuoteCNYPerUSDT = strings.TrimSpace(cnyPerUSDTRaw)
		// Preserve the reciprocal when it is exact at 18 decimals; leave it
		// empty rather than emitting a rounded value.
		cnyPerUSDT, _ := decimal.NewFromString(cnyPerUSDTRaw)
		recip := decimal.NewFromInt(1).Div(cnyPerUSDT)
		result.USDTPerCNY = recip.String()
	} else {
		result.USDTPerCNY = strings.TrimSpace(usdtPerCNYRaw)
		usdtPerCNY, _ := decimal.NewFromString(usdtPerCNYRaw)
		result.QuoteCNYPerUSDT = decimal.NewFromInt(1).Div(usdtPerCNY).String()
	}
	return result, nil
}

type nativeUsdtAmountInput struct {
	Currency         string
	BaseAmountFiat   string
	PayAmountFiat    string
	CreditBaseAmount string
	ExpectedCredit   string
	CNYPerUSDT       string
	USDTPerCNY       string
	Step             string
	MaxTailSteps     int
	AssetDecimals    int
	QuoteSource      string
	QuoteTradeType   string
	QuoteFetchedAt   string
	QuoteExpiresAt   string
}

// isFinitePositiveDecimal validates a decimal string as a positive finite
// number without accepting exponent notation.
func isFinitePositiveDecimal(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "eE+- \t\r\n") {
		return false
	}
	value, err := decimal.NewFromString(trimmed)
	if err != nil {
		return false
	}
	if !value.IsPositive() {
		return false
	}
	return !math.IsNaN(value.InexactFloat64()) && !math.IsInf(value.InexactFloat64(), 0)
}
