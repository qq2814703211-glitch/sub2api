package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

var errPaymentRateExpired = errors.New("rate quote is expired")

// EpusdtRateQuote describes the rate document also used by in-site USDT checkout.
type EpusdtRateQuote struct {
	Currency    string    `json:"currency"`
	Asset       string    `json:"asset"`
	USDTPerUnit float64   `json:"usdt_per_unit"`
	Source      string    `json:"source"`
	FetchedAt   time.Time `json:"fetched_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	TradeType   string    `json:"trade_type"`
}

type epusdtRateDocument struct {
	CNY        *epusdtRateCNY `json:"cny"`
	Source     *string        `json:"source"`
	TradeType  *string        `json:"trade_type"`
	CNYPerUSDT *float64       `json:"cny_per_usdt"`
	FetchedAt  *string        `json:"fetched_at"`
	ExpiresAt  *string        `json:"expires_at"`
}

type epusdtRateCNY struct {
	USDT *float64 `json:"usdt"`
}

func parseEpusdtRateDocument(data []byte, now time.Time) (*EpusdtRateQuote, error) {
	if len(data) == 0 || len(data) > nativeUsdtQuoteMaxBody {
		return nil, fmt.Errorf("rate response is empty or too large")
	}
	if err := rejectDuplicateJSON(data); err != nil {
		return nil, err
	}
	var doc epusdtRateDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode rate response: %w", err)
	}
	if doc.CNY == nil || doc.CNY.USDT == nil || !finitePositive(*doc.CNY.USDT) {
		return nil, fmt.Errorf("cny.usdt must be positive")
	}
	if doc.Source == nil || *doc.Source != "binance-p2p" {
		return nil, fmt.Errorf("source must be binance-p2p")
	}
	if doc.TradeType == nil || strings.TrimSpace(*doc.TradeType) != "BUY" {
		return nil, fmt.Errorf("trade_type must be BUY")
	}
	if doc.CNYPerUSDT == nil || !finitePositive(*doc.CNYPerUSDT) {
		return nil, fmt.Errorf("cny_per_usdt must be positive")
	}
	if math.Abs(*doc.CNY.USDT**doc.CNYPerUSDT-1) > 1e-12 {
		return nil, fmt.Errorf("rate directions are inconsistent")
	}
	if doc.FetchedAt == nil || doc.ExpiresAt == nil {
		return nil, fmt.Errorf("fetched_at and expires_at are required")
	}
	fetchedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*doc.FetchedAt))
	if err != nil {
		return nil, fmt.Errorf("fetched_at is invalid")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*doc.ExpiresAt))
	if err != nil {
		return nil, fmt.Errorf("expires_at is invalid")
	}
	now = now.UTC()
	if fetchedAt.After(now) {
		return nil, fmt.Errorf("fetched_at is in the future")
	}
	if !expiresAt.After(fetchedAt) || expiresAt.Sub(fetchedAt) > 5*time.Minute {
		return nil, fmt.Errorf("rate quote validity window is invalid")
	}
	if !expiresAt.After(now) {
		return nil, errPaymentRateExpired
	}
	return &EpusdtRateQuote{
		Currency:    "CNY",
		Asset:       "USDT",
		USDTPerUnit: *doc.CNY.USDT,
		Source:      strings.TrimSpace(*doc.Source),
		FetchedAt:   fetchedAt,
		ExpiresAt:   expiresAt,
		TradeType:   strings.TrimSpace(*doc.TradeType),
	}, nil
}

func rejectDuplicateJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if _, err := consumeJSONValue(decoder); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing JSON value")
		}
		return err
	}
	return nil
}

func consumeJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch delimiter := token.(type) {
	case json.Delim:
		switch delimiter {
		case '{':
			values := map[string]any{}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, fmt.Errorf("object key is not a string")
				}
				if _, exists := values[key]; exists {
					return nil, fmt.Errorf("duplicate JSON field %q", key)
				}
				value, err := consumeJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				values[key] = value
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return values, nil
		case '[':
			values := []any{}
			for decoder.More() {
				value, err := consumeJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				values = append(values, value)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return values, nil
		default:
			return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
		}
	default:
		return token, nil
	}
}

func finitePositive(value float64) bool {
	return value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}
