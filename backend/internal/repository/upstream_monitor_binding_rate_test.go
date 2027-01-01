package repository

import (
	"database/sql"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpmonBindingGroupRateDatabaseValues(t *testing.T) {
	value := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	require.Equal(t, upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateMissing},
		upmonBindingGroupRate(sql.NullString{}, UpmonRateSourceImportSnapshot, value("10"), "divide"))
	require.Equal(t, upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateOutOfRange},
		upmonBindingGroupRate(value("NaN"), UpmonRateSourceImportSnapshot, value("10"), "divide"))
	require.Equal(t, upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateMissing},
		upmonBindingGroupRate(value("NaN"), service.UpMonRateSourceBaseOverrideUnknown, value("10"), "divide"))
	require.Equal(t, upmonBindingRate{declared: 0.4, applied: 0.4},
		upmonBindingGroupRate(value("0.4"), UpmonRateSourceImportSnapshot, value("NaN"), "divide"))
	require.Equal(t, upmonBindingRate{declared: 0.4, applied: 0.04},
		upmonBindingGroupRate(value("0.4"), UpmonRateSourceImportSnapshot, value("10"), "divide"))
}
