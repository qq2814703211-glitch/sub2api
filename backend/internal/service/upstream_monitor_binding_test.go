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
		name, base, source, multiplier, mode string
		want                                 float64
		anomaly                              string
	}{
		{name: "divide", base: "0.4", source: UpMonRateSourceBaseDefault, multiplier: "10", mode: "divide", want: 0.04},
		{name: "default divide with personal override", base: "0.4", source: UpMonRateSourcePersonalOverride, multiplier: "10", want: 0.04},
		{name: "multiply", base: "0.4", source: UpMonRateSourceBaseDefault, multiplier: "10", mode: "multiply", want: 4},
		{name: "unconfigured", base: "0.4", source: UpMonRateSourcePersonalRetained, want: 0.4},
		{name: "zero multiplier", base: "0.4", multiplier: "0", want: 0.4},
		{name: "unconfigured retains legacy rounding", base: "1.23444999999999999999", want: 1.2345},
		{name: "negative multiplier retains legacy rounding", base: "1.23444999999999999999", multiplier: "-2", want: 1.2345},
		{name: "probe declaration", base: "0.4", source: UpMonProbeSource, multiplier: "10", want: 0.04},
		{name: "validate after normalization", base: "200", multiplier: "10", want: 20},
		{name: "round only after normalization", base: "0.00004", multiplier: "10", mode: "multiply", want: 0.0004},
		{name: "exact half rounding", base: "1.2345", multiplier: "10", want: 0.1235},
		{name: "divide just below a tie", base: "1.23449999999999999999", multiplier: "10", want: 0.1234},
		{name: "multiply just below a tie", base: "0.123444999999999999999", multiplier: "10", mode: "multiply", want: 1.2344},
		{name: "avoid rounding a near half upward", base: "0.00049999999999999999", multiplier: "10", anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "out of range", base: "20", multiplier: "10", mode: "multiply", anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "invalid observation", base: "0.4", source: UpMonRateSourceRatioInvalid, multiplier: "10", anomaly: UpMonBindingAnomalyRateOutOfRange},
		{name: "unknown personal override", base: "0.4", source: UpMonRateSourceBaseOverrideUnknown, multiplier: "10", anomaly: UpMonBindingAnomalyRateMissing},
		{name: "missing", multiplier: "10", anomaly: UpMonBindingAnomalyRateMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied, anomaly := UpMonBindingAccountRate(amount(tc.base), tc.source, amount(tc.multiplier), tc.mode)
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
