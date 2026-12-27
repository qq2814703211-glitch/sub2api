package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// NativeUsdtQuote is the exact quote used by the native_usdt channel. It is
// decoupled from the legacy EPUSDT gateway: the same public rate document
// shape is parsed, but the quote is fetched through the channel's own
// configured endpoint and never through the old provider instance.
type NativeUsdtQuote struct {
	Currency      string    `json:"currency"`
	Asset         string    `json:"asset"`
	CNYPerUSDT    float64   `json:"cny_per_usdt"`
	USDTPerCNY    float64   `json:"usdt_per_cny"`
	Source        string    `json:"source"`
	TradeType     string    `json:"trade_type"`
	FetchedAt     time.Time `json:"fetched_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	CNYPerUSDTRaw string    `json:"cny_per_usdt_raw"`
	USDTPerCNYRaw string    `json:"usdt_per_cny_raw"`
}

const (
	nativeUsdtQuotePath        = "/rates/cny.json"
	nativeUsdtQuoteMaxBody     = 64 << 10
	nativeUsdtQuoteHTTPTimeout = 5 * time.Second
)

// parseNativeUsdtRateDocument parses the same validated rate document the old
// gateway used (source=binance-p2p, trade_type=BUY, directions consistent,
// quote not expired) and keeps the exact decimal direction strings so amount
// calculation never passes through float rounding.
func parseNativeUsdtRateDocument(data []byte, now time.Time) (*NativeUsdtQuote, error) {
	quote, err := parseEpusdtRateDocument(data, now)
	if err != nil {
		return nil, err
	}
	var exact struct {
		CNYPerUSDT *json.Number `json:"cny_per_usdt"`
		CNY        *struct {
			USDT *json.Number `json:"usdt"`
		} `json:"cny"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&exact); err != nil {
		return nil, fmt.Errorf("decode exact rate: %w", err)
	}
	if exact.CNYPerUSDT == nil || exact.CNY == nil || exact.CNY.USDT == nil {
		return nil, fmt.Errorf("exact rate directions missing")
	}
	cnyPerUSDT := exact.CNYPerUSDT.String()
	usdtPerCNY := exact.CNY.USDT.String()
	// The exported float fields keep the same direction as the raw strings they
	// are named after: CNYPerUSDT is cny_per_usdt (CNY per 1 USDT) and
	// USDTPerCNY is cny.usdt (USDT per 1 CNY). They are parsed from the document
	// strings, never derived by inverting the other direction, so swapping one
	// of them cannot hide behind float rounding.
	cnyPerUSDTFloat, err := strconv.ParseFloat(cnyPerUSDT, 64)
	if err != nil || !finitePositive(cnyPerUSDTFloat) {
		return nil, fmt.Errorf("cny_per_usdt is not a positive float")
	}
	usdtPerCNYFloat, err := strconv.ParseFloat(usdtPerCNY, 64)
	if err != nil || !finitePositive(usdtPerCNYFloat) {
		return nil, fmt.Errorf("cny.usdt is not a positive float")
	}
	// Preserve the exact decimal string the document supplied, not a float
	// formatted back to text.
	return &NativeUsdtQuote{
		Currency:      quote.Currency,
		Asset:         quote.Asset,
		CNYPerUSDT:    cnyPerUSDTFloat,
		USDTPerCNY:    usdtPerCNYFloat,
		Source:        quote.Source,
		TradeType:     quote.TradeType,
		FetchedAt:     quote.FetchedAt,
		ExpiresAt:     quote.ExpiresAt,
		CNYPerUSDTRaw: cnyPerUSDT,
		USDTPerCNYRaw: usdtPerCNY,
	}, nil
}

// GetNativeUsdtQuote fetches the quote from the native_usdt channel's own
// quote endpoint. It does not read any EPUSDT provider instance config.
func (s *PaymentConfigService) GetNativeUsdtQuote(ctx context.Context, cfg *NativeUsdtConfig) (*NativeUsdtQuote, error) {
	if s != nil && s.nativeUsdtQuoteFunc != nil {
		return s.nativeUsdtQuoteFunc(ctx, cfg)
	}
	if cfg == nil || strings.TrimSpace(cfg.QuoteURL) == "" {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	endpoint, err := nativeUsdtQuoteURL(cfg.QuoteURL)
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable").
			WithMetadata(map[string]string{"reason": err.Error()})
	}
	client := &http.Client{}
	if s.rateHTTPClient != nil {
		*client = *s.rateHTTPClient
	}
	client.Timeout = nativeUsdtQuoteHTTPTimeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, nativeUsdtQuoteMaxBody+1))
	if err != nil || len(body) > nativeUsdtQuoteMaxBody || resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	quote, err := parseNativeUsdtRateDocument(body, time.Now().UTC())
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	if cfg.QuoteTTLSeconds > 0 {
		maxExpiry := quote.FetchedAt.Add(time.Duration(cfg.QuoteTTLSeconds) * time.Second)
		if maxExpiry.Before(quote.ExpiresAt) {
			quote.ExpiresAt = maxExpiry
		}
	}
	if !quote.ExpiresAt.After(time.Now().UTC()) {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	return quote, nil
}

func nativeUsdtQuoteURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("quote url must be HTTPS without credentials, query, or fragment")
	}
	if strings.TrimRight(parsed.Path, "/") != nativeUsdtQuotePath {
		return "", fmt.Errorf("quote url path must be %s", nativeUsdtQuotePath)
	}
	parsed.Path = nativeUsdtQuotePath
	parsed.RawPath = ""
	return parsed.String(), nil
}

// nativeUsdtRequireFreshQuote applies the expiry check shared by order entry
// and the in-transaction re-check after the per-user lock.
func nativeUsdtRequireFreshQuote(quote *NativeUsdtQuote, now time.Time) error {
	if quote == nil {
		return infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	if !quote.ExpiresAt.After(now) {
		return infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_EXPIRED", "native usdt quote is expired")
	}
	return nil
}

// nativeUsdtQuoteExactDirections returns the exact decimal strings to feed
// into calculateNativeUsdtAmounts, verifying the stored quote has not expired.
func nativeUsdtQuoteExactDirections(quote *NativeUsdtQuote, now time.Time) (cnyPerUSDT, usdtPerCNY string, err error) {
	if quote == nil {
		return "", "", infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is unavailable")
	}
	if quote.Currency != payment.DefaultPaymentCurrency {
		return "", "", infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote currency mismatch")
	}
	if err := nativeUsdtRequireFreshQuote(quote, now); err != nil {
		return "", "", err
	}
	if !isFinitePositiveDecimal(quote.CNYPerUSDTRaw) && !isFinitePositiveDecimal(quote.USDTPerCNYRaw) {
		return "", "", infraerrors.ServiceUnavailable("NATIVE_USDT_QUOTE_UNAVAILABLE", "native usdt quote is malformed")
	}
	if quote.CNYPerUSDTRaw != "" {
		return quote.CNYPerUSDTRaw, "", nil
	}
	return "", quote.USDTPerCNYRaw, nil
}

func finitePositiveFloat(value float64) bool {
	return value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}
