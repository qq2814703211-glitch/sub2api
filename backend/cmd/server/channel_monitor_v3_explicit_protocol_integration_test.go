//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3ExplicitProtocolReview(t *testing.T) {
	db := openMonitorGatewayTestDB(t)
	t.Setenv("REDIS_DB", "1")
	ctx := context.Background()
	if err := repository.ApplyMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	type routeCase struct {
		name          string
		publicModel   string
		upstreamModel string
		platform      string
		path          string
		groupID       int64
		calls         atomic.Int64
	}
	cases := []*routeCase{
		{name: "review-explicit-openai", publicModel: "jev-latest", upstreamModel: "gpt-4o-mini", platform: service.PlatformOpenAI, path: "/v1/chat/completions"},
		{name: "review-explicit-typesafe", publicModel: "review-system-one", upstreamModel: "jev-latest", platform: service.PlatformTypeSafe, path: "/v1/systemone"},
	}
	for _, tc := range cases {
		tc := tc
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.URL.Path != tc.path || body.Model != tc.upstreamModel {
				t.Errorf("unexpected upstream request group=%s path=%s model=%s", tc.name, r.URL.Path, body.Model)
				http.Error(w, "wrong upstream protocol or model", http.StatusBadRequest)
				return
			}
			tc.calls.Add(1)
			if tc.platform == service.PlatformTypeSafe {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"model":"jev-latest","answers":{"probe":{"value":true}},"usage":{"input_tokens":1,"output_tokens":1}}`)
				return
			}
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"review\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"1\"}}]}\n\n", tc.upstreamModel)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"review","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"1"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, tc.upstreamModel)
		}))
		t.Cleanup(upstream.Close)
		if err := db.QueryRowContext(ctx, `INSERT INTO groups(name,platform,status,subscription_type,is_exclusive,rate_multiplier) VALUES($1,'composite','active','standard',false,1) RETURNING id`, tc.name).Scan(&tc.groupID); err != nil {
			t.Fatal(err)
		}
		credentials, _ := json.Marshal(map[string]any{"base_url": upstream.URL, "api_key": "review-local-fixture-key", "model_mapping": map[string]string{tc.upstreamModel: tc.upstreamModel}})
		var accountID int64
		if err := db.QueryRowContext(ctx, `INSERT INTO accounts(name,platform,type,credentials,extra,status,schedulable,concurrency,priority) VALUES($1,$2,'apikey',$3::jsonb,'{"openai_responses_supported":false}','active',true,5,1) RETURNING id`, tc.name, tc.platform, string(credentials)).Scan(&accountID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO account_groups(account_id,group_id,priority) VALUES($1,$2,1)`, accountID, tc.groupID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO composite_model_routes(group_id,public_model,match_type,target_platform,upstream_model,endpoint,priority,enabled) VALUES($1,$2,'exact',$3,$4,'any',1,true)`, tc.groupID, tc.publicModel, tc.platform, tc.upstreamModel); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES('channel_monitor_v3_enabled','true') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`); err != nil {
		t.Fatal(err)
	}
	app, err := initializeApplication(handler.BuildInfo{Version: "review-explicit-protocol", BuildType: "source"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app.ChannelMonitorV3Prober.BindGateway(listener.Addr().(*net.TCPAddr))
	go func() { _ = app.Server.Serve(listener) }()
	defer func() { _ = app.Server.Shutdown(context.Background()) }()
	base := "http://" + listener.Addr().String()
	repo := repository.NewChannelMonitorV3Repository(db)
	configs := []service.ChannelMonitorV3Group{}
	for _, tc := range cases {
		credential, err := repo.EnsureProbeKey(ctx, tc.groupID)
		if err != nil {
			t.Fatal(err)
		}
		var body []byte
		if tc.platform == service.PlatformTypeSafe {
			body, _ = json.Marshal(map[string]any{"model": tc.publicModel, "state": "1", "questions": map[string]any{"probe": map[string]string{"type": "noul", "instructions": "Is this the digit 1?"}}})
		} else {
			body, _ = json.Marshal(map[string]any{"model": tc.publicModel, "stream": false, "messages": []map[string]string{{"role": "user", "content": "Return 1"}}})
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+tc.path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", service.ProbeUserAgent)
		req.Header.Set("Authorization", "Bearer "+credential.Key)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Logf("manual group=%s model=%s target=%s upstream_model=%s path=%s http=%d upstream_calls=%d", tc.name, tc.publicModel, tc.platform, tc.upstreamModel, tc.path, resp.StatusCode, tc.calls.Load())
		if resp.StatusCode != http.StatusOK || tc.calls.Load() != 1 {
			t.Fatalf("ordinary route control failed group=%s http=%d body=%s calls=%d", tc.name, resp.StatusCode, data, tc.calls.Load())
		}
		configs = append(configs, service.ChannelMonitorV3Group{GroupID: tc.groupID, Enabled: true, ProbeEnabled: true, Probe: service.ChannelMonitorV3Probe{PrimaryModel: tc.publicModel, IntervalSeconds: 300}})
	}
	data, err := json.Marshal(configs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE channel_monitor_v3_config SET enabled=true, groups=$1 WHERE id=1`, string(data)); err != nil {
		t.Fatal(err)
	}
	if err := app.ChannelMonitorV3Runner.ProbeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		var status, model string
		var ttft sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT status,model,ttft_ms FROM channel_monitor_v3_probe_samples WHERE group_id=$1 ORDER BY id DESC LIMIT 1`, tc.groupID).Scan(&status, &model, &ttft); err != nil {
			t.Fatal(err)
		}
		t.Logf("probe group=%s public_model=%s target=%s upstream_calls=1->%d pg_status=%s pg_model=%s pg_ttft=%v", tc.name, tc.publicModel, tc.platform, tc.calls.Load(), status, model, ttft)
		if status != "operational" || tc.calls.Load() != 2 || model != tc.publicModel {
			t.Errorf("valid Composite route must probe successfully group=%s status=%s model=%s calls=%d", tc.name, status, model, tc.calls.Load())
		}
	}
	// V3 requests use normal credit billing (migration 933). Both manual
	// requests and both scheduled samples must stay on the system identity.
	var systemUsage, ordinaryUsage, distinctGroups int
	var creditCost, balance float64
	require.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `SELECT
			COUNT(*) FILTER (WHERE u.signup_source = 'channel_monitor_v3'),
			COUNT(*) FILTER (WHERE u.signup_source IS DISTINCT FROM 'channel_monitor_v3'),
			COUNT(DISTINCT l.group_id), COALESCE(SUM(l.actual_cost), 0), COALESCE(MIN(u.balance), 0)
			FROM usage_logs l JOIN users u ON u.id = l.user_id WHERE l.group_id IN ($1,$2)`,
			cases[0].groupID, cases[1].groupID).Scan(&systemUsage, &ordinaryUsage, &distinctGroups, &creditCost, &balance) == nil && systemUsage == 4
	}, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, ordinaryUsage)
	require.Equal(t, 2, distinctGroups)
	require.Positive(t, creditCost)
	require.InDelta(t, -creditCost, balance, 1e-8)
	t.Logf("fixture_state=%s system_usage_logs=%d", os.Getenv("SUB2API_MONITOR_GATEWAY_TEST_STATE"), systemUsage)
}
