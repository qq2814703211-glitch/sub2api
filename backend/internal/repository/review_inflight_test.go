//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	mw "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type reviewQueryGate struct {
	sqlExecutor
	query          string
	ready, release chan struct{}
}

func (g *reviewQueryGate) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if q == g.query {
		close(g.ready)
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.sqlExecutor.QueryContext(ctx, q, args...)
}

func TestReviewInFlightBackfill(t *testing.T) {
	for _, model := range []bool{false, true} {
		label := "daily"
		if model {
			label = "model"
		}
		t.Run(label, func(t *testing.T) {
			fx := newUsageHTTPFixture(t)
			today, _, old := fx.seedRows(t)
			fx.backfill(t, today, old)
			control := requireHTTPMatchesRaw(t, fx, "before")
			require.Equal(t, 8.75, usageTotalCost(t, control))
			query := keyLifetimeTotalsSQL
			insert := "INSERT INTO usage_key_daily"
			if model {
				query = keyModelPointsSQL
				insert = "INSERT INTO usage_key_model_daily"
			}
			g := &reviewQueryGate{integrationDB, query, make(chan struct{}), make(chan struct{})}
			bg := newR4Gate(insert, 2)
			readDaily := newUsageKeyDailyRollupRepositoryWithSQL(g)
			readModel := newUsageKeyModelDailyRollupRepositoryWithSQL(g)
			svc := service.ProvideUsageService(NewUsageLogRepository(integrationEntClient, integrationDB), nil, integrationEntClient, nil, nil, readDaily, readModel)
			h := handler.NewGatewayHandler(nil, nil, nil, nil, nil, nil, nil, svc, nil, nil, nil, nil, nil, nil, nil)
			r := gin.New()
			r.GET("/v1/usage", func(c *gin.Context) {
				c.Set(string(mw.ContextKeyUser), mw.AuthSubject{UserID: fx.f.userID})
				c.Set(string(mw.ContextKeyAPIKey), &service.APIKey{ID: fx.f.apiKeyID, UserID: fx.f.userID, Quota: 1, Status: service.StatusAPIKeyActive})
				h.Usage(c)
			})
			srv := httptest.NewServer(r)
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/usage", nil)
			require.NoError(t, err)
			type result struct {
				m map[string]any
				e error
			}
			ch := make(chan result, 1)
			go func() {
				rsp, e := http.DefaultClient.Do(req)
				var m map[string]any
				if e == nil {
					defer rsp.Body.Close()
					e = json.NewDecoder(rsp.Body).Decode(&m)
				}
				ch <- result{m, e}
			}()
			select {
			case <-g.ready:
			case <-ctx.Done():
				t.Fatal("read gate not hit")
			}
			done := make(chan error, 1)
			go func() {
				var e error
				if model {
					w := newUsageKeyModelDailyRollupRepositoryWithSQL(bg)
					w.lockDB = integrationDB
					_, e = w.BackfillAll(ctx, 1)
				} else {
					w := newUsageKeyDailyRollupRepositoryWithSQL(bg)
					w.lockDB = integrationDB
					_, e = w.BackfillAll(ctx, 1)
				}
				done <- e
			}()
			bg.wait(t)
			mid := requireHTTPMatchesRaw(t, fx, "fresh-reader-during-backfill")
			close(g.release)
			got := <-ch
			close(bg.release)
			require.NoError(t, <-done)
			require.NoError(t, got.e)
			after := requireHTTPMatchesRaw(t, fx, "after")
			t.Logf("%s cost before=%v in_flight=%v fresh=%v after=%v; yesterday requests in_flight=%v raw=%v", label, usageTotalCost(t, control), usageTotalCost(t, got.m), usageTotalCost(t, mid), usageTotalCost(t, after), modelRequests(t, got.m, "yesterday"), modelRequests(t, control, "yesterday"))
			require.Equal(t, control, got.m)
		})
	}
}
