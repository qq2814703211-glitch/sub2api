package repository_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolHeaderTimeoutIsLocal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(1500 * time.Millisecond):
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	cfg := &config.Config{}
	cfg.Gateway.ResponseHeaderTimeout = 1
	client := repository.NewHTTPUpstream(cfg)
	for _, profile := range []service.HTTPUpstreamProfile{service.HTTPUpstreamProfileDeepSeekMedia, service.HTTPUpstreamProfileDefault} {
		t.Run(string(profile), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(service.WithHTTPUpstreamProfile(ctx, profile), http.MethodPost, server.URL, nil)
			require.NoError(t, err)
			resp, err := client.Do(req, "", 1, 1)
			if profile == service.HTTPUpstreamProfileDefault {
				var timeout net.Error
				require.True(t, errors.As(err, &timeout) && timeout.Timeout())
				require.NoError(t, ctx.Err())
				return
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, resp.Body.Close()) }()
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		})
	}
}
