package service

import (
	"context"
	"math"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
)

// NativeUsdtCheckoutQuote is the user-facing estimate before an order
// reserves its unique payable amount.
type NativeUsdtCheckoutQuote struct {
	Source     string    `json:"source"`
	TradeType  string    `json:"trade_type"`
	CNYPerUSDT float64   `json:"cny_per_usdt"`
	FetchedAt  time.Time `json:"fetched_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	PayCNY     string    `json:"pay_cny,omitempty"`
	BaseUSDT   string    `json:"base_usdt,omitempty"`
}

// GetNativeUsdtCheckoutQuote reads the rate and optionally prices a recharge.
func (s *PaymentConfigService) GetNativeUsdtCheckoutQuote(ctx context.Context, amount *float64) (*NativeUsdtCheckoutQuote, error) {
	unavailable := infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	flags, err := s.settingRepo.GetMultiple(ctx, []string{SettingPaymentEnabled, SettingNativeUsdtEnabled, SettingBalancePayDisabled})
	if err != nil {
		return nil, unavailable
	}
	if flags[SettingPaymentEnabled] != "true" {
		return nil, infraerrors.Forbidden("PAYMENT_DISABLED", "payment system is disabled")
	}
	if flags[SettingNativeUsdtEnabled] != "true" {
		return nil, infraerrors.Forbidden("NATIVE_USDT_DISABLED", "in-site USDT recharge is disabled")
	}
	if flags[SettingBalancePayDisabled] == "true" {
		return nil, infraerrors.Forbidden("BALANCE_PAYMENT_DISABLED", "balance recharge has been disabled")
	}
	cfg, err := s.GetNativeUsdtConfig(ctx)
	if err != nil {
		return nil, unavailable
	}
	if !cfg.Enabled {
		return nil, infraerrors.Forbidden("NATIVE_USDT_DISABLED", "in-site USDT recharge is disabled")
	}
	if err := validateNativeUsdtSettings(cfg); err != nil || len(s.NativeUsdtAvailableNetworks(cfg)) == 0 {
		return nil, unavailable
	}
	if amount != nil {
		if err := validateNativeUsdtAmount(*amount, cfg); err != nil {
			return nil, err
		}
	}

	quote, err := s.GetNativeUsdtQuote(ctx, cfg)
	if err != nil {
		if infraerrors.Reason(err) == "NATIVE_USDT_QUOTE_EXPIRED" {
			return nil, nativeUsdtExpiredQuoteError()
		}
		return nil, unavailable
	}
	now := time.Now()
	if _, _, err := nativeUsdtQuoteExactDirections(quote, now); err != nil {
		return nil, err
	}
	res := &NativeUsdtCheckoutQuote{
		Source:     quote.Source,
		TradeType:  quote.TradeType,
		CNYPerUSDT: quote.CNYPerUSDT,
		FetchedAt:  quote.FetchedAt.UTC(),
		ExpiresAt:  quote.ExpiresAt.UTC(),
	}
	if amount == nil {
		return res, nil
	}

	// Before network selection, two decimals are sufficient for the base
	// payment shared by all supported networks.
	amounts, _, err := priceNativeUsdtCheckout(*amount, cfg, quote, now, nativeUsdtPayableDecimals, "")
	if err != nil {
		if infraerrors.Reason(err) != "INVALID_AMOUNT" {
			return nil, unavailable
		}
		return nil, err
	}
	baseUSDT, err := decimal.NewFromString(amounts.BaseUSDT)
	if err != nil {
		return nil, unavailable
	}
	res.PayCNY = amounts.PayAmount
	res.BaseUSDT = baseUSDT.StringFixed(nativeUsdtPayableDecimals)
	return res, nil
}

// priceNativeUsdtCheckout shares the fiat fee, credit and USDT conversion
// used by the estimate and the order before it reserves a payable slot.
func priceNativeUsdtCheckout(amount float64, cfg *NativeUsdtConfig, quote *NativeUsdtQuote, now time.Time, assetDecimals int, chainFamily usdt.ChainFamily) (*NativeUsdtAmounts, float64, error) {
	cnyPerUSDT, usdtPerCNY, err := nativeUsdtQuoteExactDirections(quote, now)
	if err != nil {
		return nil, 0, err
	}
	payAmount, _, err := calculateCreateOrderPayAmount(amount, cfg.FeeRate, payment.DefaultPaymentCurrency)
	if err != nil {
		return nil, 0, err
	}
	creditedBalance := calculateCreditedBalance(amount, cfg.BalanceMultiplier)
	if math.IsInf(creditedBalance, 0) {
		return nil, 0, infraerrors.BadRequest("INVALID_AMOUNT", "expected credit is too large")
	}
	baseFiat := decimal.NewFromFloat(amount).StringFixed(2)
	amounts, err := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency:         payment.DefaultPaymentCurrency,
		BaseAmountFiat:   baseFiat,
		PayAmountFiat:    payAmount,
		CreditBaseAmount: baseFiat,
		ExpectedCredit:   decimal.NewFromFloat(creditedBalance).StringFixed(2),
		CNYPerUSDT:       cnyPerUSDT,
		USDTPerCNY:       usdtPerCNY,
		AssetDecimals:    assetDecimals,
		ChainFamily:      chainFamily,
		QuoteSource:      quote.Source,
		QuoteTradeType:   quote.TradeType,
		QuoteFetchedAt:   quote.FetchedAt.UTC().Format(time.RFC3339Nano),
		QuoteExpiresAt:   quote.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, 0, err
	}
	return amounts, creditedBalance, nil
}
