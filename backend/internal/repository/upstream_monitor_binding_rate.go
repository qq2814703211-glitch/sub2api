package repository

import (
	"database/sql"
	"math"

	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonBindingRate struct {
	declared float64
	applied  float64
	anomaly  string
}

// Group observations and imports store the upstream ratio including any personal
// override. Convert that declaration to the account cost basis at write-back.
func upmonBindingGroupRate(base sql.NullString, source string, multiplier sql.NullString, mode string) upmonBindingRate {
	var baseValue, configured *decimal.Decimal
	var declared float64
	// A failed observation can leave an earlier declaration in storage.
	if base.Valid && source != service.UpMonRateSourceBaseOverrideUnknown && source != service.UpMonRateSourceRatioInvalid {
		parsed, err := decimal.NewFromString(base.String)
		if err != nil {
			return upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateOutOfRange}
		}
		declared = parsed.InexactFloat64()
		if math.IsInf(declared, 0) {
			return upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateOutOfRange}
		}
		baseValue = &parsed
	}
	if multiplier.Valid {
		// Legacy non-finite settings use the same unconfigured fallback as a
		// nonpositive multiplier. A non-finite group declaration is unusable.
		if parsed, err := decimal.NewFromString(multiplier.String); err == nil {
			configured = &parsed
		}
	}
	rate, anomaly := service.UpMonBindingAccountRate(baseValue, source, configured, mode)
	return upmonBindingRate{declared: declared, applied: rate, anomaly: anomaly}
}

// Batch-image quotes historically used the group price before any recharge
// conversion. Preserve its independent range and rounding at both boundaries.
func (r upmonBindingRate) batchPrice() *float64 {
	raw := decimal.NewFromFloat(r.declared)
	price, anomaly := service.UpstreamMonitorBindingBaseRate(&raw)
	if anomaly != "" {
		return nil
	}
	return &price
}

// A pre-conversion account may only have its original manual price. It may
// legitimately be zero or above the automatic write-back maximum.
func previousUpmonBatchPrice(snapshot map[string]any, current float64) float64 {
	data, _ := snapshot["data"].(map[string]any)
	price, ok := data["batch_image_price_multiplier"].(float64)
	if snapshot["source"] == service.UpMonBindingRateSourceBinding && ok && price >= 0 && price <= upmonBindingRestoreRateMax {
		return price
	}
	return current
}
