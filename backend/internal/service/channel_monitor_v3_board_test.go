package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3ParseFilterIncludesCurrentBucket(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*60*60)
	for _, tt := range []struct {
		name       string
		rangeValue string
		now        time.Time
	}{
		{name: "default at boundary", now: time.Date(2026, 12, 15, 15, 40, 0, 0, zone)},
		{name: "explicit within bucket", rangeValue: "90m", now: time.Date(2026, 12, 15, 15, 43, 27, 0, zone)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := ChannelMonitorV3Service{now: func() time.Time { return tt.now }}
			filter, err := svc.ParseFilter(tt.rangeValue, nil, nil, nil)
			require.NoError(t, err)
			require.Equal(t, "90m", filter.Range)
			require.Equal(t, time.Date(2026, 12, 15, 14, 15, 0, 0, zone).UTC(), filter.Start)
			require.Equal(t, time.Date(2026, 12, 15, 15, 45, 0, 0, zone).UTC(), filter.End)
			require.Equal(t, 5*time.Minute, filter.Bucket)
			require.EqualValues(t, 18, filter.End.Sub(filter.Start)/filter.Bucket)
			require.False(t, tt.now.Before(filter.End.Add(-filter.Bucket)))
			require.True(t, tt.now.Before(filter.End))
		})
	}
}
