package service

import (
	"fmt"
	"math"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
)

const nativeUsdtPayableDecimals = 2

var nativeUsdtPayableStep = decimal.New(1, -nativeUsdtPayableDecimals)

// NativeUsdtAmounts is the exact, frozen amount plan for one native_usdt
// order. Every monetary value is carried as a decimal string plus the integer
// minimal-unit value used for chain matching; no float ever decides the
// payable quantity.
type NativeUsdtAmounts struct {
	Currency           string
	BaseAmount         string // fiat amount charged before fee (order.Amount base)
	PayAmount          string // fiat payable after fee (order.PayAmount)
	CreditBaseAmount   string // balance credited base before multiplier
	ExpectedCredit     string // balance credited after multiplier (order.Amount)
	QuoteCNYPerUSDT    string // cny_per_usdt direction from the quote
	USDTPerCNY         string // reciprocal, when the quote is CNY/USDT
	BaseUSDT           string // payable without tail (decimal)
	BaseRawUnits       string // payable without tail in minimal units (integer string)
	PayableUSDT        string // final payable after tail (decimal)
	PayableRawUnits    string // final payable in minimal units (integer string)
	TailRawUnits       string // payable - base, minimal units
	TailSteps          int    // number of steps added
	StepUSDT           string
	AssetDecimals      int
	QuoteSource        string
	QuoteTradeType     string
	QuoteFetchedAt     string
	QuoteExpiresAt     string
	stepRawUnits       string
	maxPayableRawUnits decimal.Decimal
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
	if input.AssetDecimals < nativeUsdtPayableDecimals || input.AssetDecimals > 18 {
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

	// Use EPUSDT's minimum of 0.01 USDT and round the conversion to the
	// nearest cent, with exact decimal ties rounded up. Asset decimals only
	// determine how many raw units the rounded amount represents.
	numerator, denominator := fiatPay, decimal.NewFromInt(1)
	if cnyPerUSDTRaw != "" {
		denominator, err = decimal.NewFromString(cnyPerUSDTRaw)
		if err != nil || !denominator.IsPositive() {
			return nil, infraerrors.BadRequest("INVALID_QUOTE", "cny_per_usdt must be positive")
		}
	} else {
		usdtPerCNY, parseErr := decimal.NewFromString(usdtPerCNYRaw)
		if parseErr != nil || !usdtPerCNY.IsPositive() {
			return nil, infraerrors.BadRequest("INVALID_QUOTE", "usdt_per_cny must be positive")
		}
		numerator = fiatPay.Mul(usdtPerCNY)
	}
	if numerator.LessThan(nativeUsdtPayableStep.Mul(denominator)) {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "payable amount is below 0.01 USDT").
			WithMetadata(map[string]string{"min_usdt": nativeUsdtPayableStep.String()})
	}
	baseUSDT := numerator.DivRound(denominator, nativeUsdtPayableDecimals)
	baseRaw, err := decimalToRawUnits(baseUSDT, input.AssetDecimals)
	if err != nil {
		return nil, infraerrors.InternalServer("NATIVE_USDT_AMOUNT_INVARIANT", "payable USDT cannot be represented in raw units").WithCause(err)
	}
	// The intent column is NUMERIC(38,18). Solana token transfers have a
	// smaller raw-unit limit because their amounts are unsigned 64-bit integers.
	assetDecimals := int32(input.AssetDecimals)
	maxRaw := decimal.New(1, 20).Sub(nativeUsdtPayableStep).Shift(assetDecimals)
	if input.ChainFamily == usdt.FamilySolana {
		maxRaw = decimal.NewFromUint64(math.MaxUint64)
	}
	if baseRaw.GreaterThan(maxRaw) {
		return nil, infraerrors.BadRequest("INVALID_AMOUNT", "payable USDT exceeds the supported range")
	}

	result := &NativeUsdtAmounts{
		Currency:           currency,
		CreditBaseAmount:   creditBase.StringFixed(2),
		ExpectedCredit:     expectedCredit.StringFixed(2),
		BaseUSDT:           baseUSDT.String(),
		BaseRawUnits:       baseRaw.String(),
		StepUSDT:           nativeUsdtPayableStep.String(),
		AssetDecimals:      input.AssetDecimals,
		QuoteSource:        quoteSource,
		QuoteTradeType:     strings.TrimSpace(input.QuoteTradeType),
		QuoteFetchedAt:     strings.TrimSpace(input.QuoteFetchedAt),
		QuoteExpiresAt:     strings.TrimSpace(input.QuoteExpiresAt),
		stepRawUnits:       nativeUsdtPayableStep.Shift(assetDecimals).String(),
		maxPayableRawUnits: maxRaw,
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
		// The reciprocal is for display. The order used the source direction above.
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
	AssetDecimals    int
	ChainFamily      usdt.ChainFamily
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
