package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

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
