//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3CompositeProbeRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		routes    []CompositeModelRoute
		ownership CompositeModelOwnership
		systemOne bool
	}{
		{
			name:   "explicit OpenAI overrides TypeSafe model name",
			model:  "jev-latest",
			routes: []CompositeModelRoute{{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-4o-mini", Enabled: true}},
		},
		{
			name:      "explicit TypeSafe overrides unknown model name",
			model:     "review-system-one",
			routes:    []CompositeModelRoute{{GroupID: 7, PublicModel: "review-system-one", TargetPlatform: PlatformTypeSafe, UpstreamModel: "jev-latest", Enabled: true}},
			systemOne: true,
		},
		{
			name:   "prefix route overrides TypeSafe model name",
			model:  "jev-latest",
			routes: []CompositeModelRoute{{GroupID: 7, PublicModel: "jev-", MatchType: CompositeRouteMatchPrefix, TargetPlatform: PlatformOpenAI, Enabled: true}},
		},
		{
			name:  "exact route precedes prefix route",
			model: "jev-latest",
			routes: []CompositeModelRoute{
				{GroupID: 7, PublicModel: "jev-", MatchType: CompositeRouteMatchPrefix, TargetPlatform: PlatformOpenAI, Enabled: true},
				{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformTypeSafe, Enabled: true},
			},
			systemOne: true,
		},
		{
			name:  "Chat Completions route precedes any route",
			model: "jev-latest",
			routes: []CompositeModelRoute{
				{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformTypeSafe, Endpoint: CompositeRouteEndpointAny, Enabled: true},
				{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformOpenAI, Endpoint: CompositeRouteEndpointChatCompletions, Enabled: true},
			},
		},
		{
			name:      "disabled route keeps detector fallback",
			model:     "jev-latest",
			routes:    []CompositeModelRoute{{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformOpenAI}},
			systemOne: true,
		},
		{
			name:      "other group route keeps detector fallback",
			model:     "jev-latest",
			routes:    []CompositeModelRoute{{GroupID: 8, PublicModel: "jev-latest", TargetPlatform: PlatformOpenAI, Enabled: true}},
			systemOne: true,
		},
		{
			name:      "account ownership precedes model name",
			model:     "jev-latest",
			ownership: CompositeModelOwnership{Matched: true, TargetPlatform: PlatformOpenAI},
		},
		{
			name:      "account ownership exposes TypeSafe alias",
			model:     "private-system-one",
			ownership: CompositeModelOwnership{Matched: true, TargetPlatform: PlatformTypeSafe},
			systemOne: true,
		},
		{
			name:      "explicit route precedes account ownership",
			model:     "jev-latest",
			routes:    []CompositeModelRoute{{GroupID: 7, PublicModel: "jev-latest", TargetPlatform: PlatformOpenAI, Enabled: true}},
			ownership: CompositeModelOwnership{Matched: true, TargetPlatform: PlatformTypeSafe},
		},
		{
			name:      "account pool stays on compatible ingress",
			model:     "jev-latest",
			ownership: CompositeModelOwnership{CandidatePlatforms: []string{PlatformOpenAI, PlatformAnthropic}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewCompositeRouteResolver(compositeRouteRepoStub{routes: tc.routes})
			resolver.SetModelOwnershipResolver(func(_ context.Context, groupID int64, model string) (CompositeModelOwnership, error) {
				assert.Equal(t, int64(7), groupID)
				assert.Equal(t, tc.model, model)
				return tc.ownership, nil
			})
			var calls atomic.Int64
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, tc.model, body["model"], "the gateway receives the configured public model")
				if tc.systemOne {
					assert.Equal(t, "/v1/systemone", r.URL.Path)
					assert.Equal(t, "application/json", r.Header.Get("Accept"))
					assert.NotNil(t, body["questions"])
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"answers":{"probe":{"value":true}}}`)
				} else {
					assert.Equal(t, "/v1/chat/completions", r.URL.Path)
					assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
					assert.Equal(t, true, body["stream"])
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n")
				}
			}))
			defer endpoint.Close()
			prober := NewChannelMonitorV3Prober(resolver)
			prober.BindGateway(endpoint.Listener.Addr().(*net.TCPAddr))
			latency, err := prober.ProbeGroup(t.Context(), ChannelMonitorV3ProbeCredential{GroupID: 7, Platform: PlatformComposite, Key: "fixture"}, tc.model)
			require.NoError(t, err)
			require.Equal(t, int64(1), calls.Load())
			if tc.systemOne {
				require.Nil(t, latency)
			} else {
				require.NotNil(t, latency)
			}
		})
	}
}

func TestChannelMonitorV3SystemOneProbeUsesNativeIngressRoute(t *testing.T) {
	resolver := NewCompositeRouteResolver(compositeRouteRepoStub{routes: []CompositeModelRoute{
		{GroupID: 7, PublicModel: "gpt-4o-mini", TargetPlatform: PlatformTypeSafe, Endpoint: CompositeRouteEndpointChatCompletions, Enabled: true},
		{GroupID: 7, PublicModel: "gpt-4o-mini", TargetPlatform: PlatformOpenAI, Endpoint: CompositeRouteEndpointAny, Enabled: true},
	}})
	prober := NewChannelMonitorV3Prober(resolver)
	systemOne, err := prober.usesSystemOneProbe(t.Context(), ChannelMonitorV3ProbeCredential{GroupID: 7, Platform: PlatformComposite}, "gpt-4o-mini")
	require.NoError(t, err)
	require.False(t, systemOne, "System One requires a TypeSafe route on its actual native ingress")
}

type monitorCompositeRouteErrorRepo struct {
	CompositeModelRouteRepository
	err error
}

func (r monitorCompositeRouteErrorRepo) ListByGroup(context.Context, int64, bool) ([]CompositeModelRoute, error) {
	return nil, r.err
}

func TestChannelMonitorV3CompositeProbeRouteFailure(t *testing.T) {
	lookupErr := errors.New("route lookup unavailable")
	resolver := NewCompositeRouteResolver(monitorCompositeRouteErrorRepo{err: lookupErr})
	var calls atomic.Int64
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer endpoint.Close()
	prober := NewChannelMonitorV3Prober(resolver)
	prober.BindGateway(endpoint.Listener.Addr().(*net.TCPAddr))
	_, err := prober.ProbeGroup(t.Context(), ChannelMonitorV3ProbeCredential{GroupID: 7, Platform: PlatformComposite, Key: "fixture"}, "jev-latest")
	require.ErrorIs(t, err, lookupErr)
	require.Zero(t, calls.Load())
}
