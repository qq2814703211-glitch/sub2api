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
		upmonBindingGroupRate(sql.NullString{}, UpmonRateSourceImportSnapshot))
	require.Equal(t, upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateOutOfRange},
		upmonBindingGroupRate(value("NaN"), UpmonRateSourceImportSnapshot))
	require.Equal(t, upmonBindingRate{anomaly: service.UpMonBindingAnomalyRateMissing},
		upmonBindingGroupRate(value("NaN"), service.UpMonRateSourceBaseOverrideUnknown))
	require.Equal(t, upmonBindingRate{declared: 0.4, applied: 0.4},
		upmonBindingGroupRate(value("0.4"), UpmonRateSourceImportSnapshot))
}
