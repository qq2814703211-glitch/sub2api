package service

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestUpMonBindingAccountRate(t *testing.T) {
	amount := func(raw string) *decimal.Decimal {
		if raw == "" {
			return nil
		}
		return new(decimal.RequireFromString(raw))
	}
	for _, tc := range []struct {
		name, base, source string
		want               float64
		anomaly            string
	}{
		{name: "group default", base: "0.4", source: UpMonRateSourceBaseDefault, want: 0.4},
		{name: "personal override", base: "0.4", source: UpMonRateSourcePersonalOverride, want: 0.4},
		{name: "preserve account rounding", base: "1.23444999999999999999", want: 1.2345},
		{name: "probe declaration", base: "0.4", source: UpMonProbeSource, want: 0.4},
		{name: "out of range", base: "200", anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "too small", base: "0.00004", anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "invalid observation", base: "0.4", source: UpMonRateSourceRatioInvalid, anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "unknown personal override", base: "0.4", source: UpMonRateSourceBaseOverrideUnknown, anomaly: UpMonBindingAnomalyRateMissing},
		{name: "missing", anomaly: UpMonBindingAnomalyRateMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied, anomaly := UpMonBindingAccountRate(amount(tc.base), tc.source)
			require.Equal(t, tc.want, applied)
			require.Equal(t, tc.anomaly, anomaly)
		})
	}
}

func TestUpstreamMonitorBindingFieldOnlyIfUnbound(t *testing.T) {
	for _, tt := range []struct {
		name  string
		field string
		want  bool
	}{
		{name: "omitted", field: `{"group_id":7}`},
		{name: "false", field: `{"group_id":7,"only_if_unbound":false}`},
		{name: "true", field: `{"group_id":7,"only_if_unbound":true}`, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			update, err := UpstreamMonitorBindingField(json.RawMessage(tt.field))
			require.NoError(t, err)
			require.Equal(t, &UpstreamMonitorBindingUpdate{
				Target: &UpstreamMonitorBindingTarget{GroupID: 7, OnlyIfUnbound: tt.want},
			}, update)
		})
	}

	_, err := UpstreamMonitorBindingField(json.RawMessage(`{"group_id":7,"only_if_unbound":"true"}`))
	require.ErrorIs(t, err, ErrUpstreamMonitorBindingInvalid)
}
