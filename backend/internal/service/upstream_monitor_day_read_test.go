//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestUpMonNewAPICostConversion(t *testing.T) {
	manual := decimal.NewFromInt(5)
	for _, tt := range []struct {
		name, status, mode string
		configured         *decimal.Decimal
		want, effective    string
		multiplier         string
	}{
		{"automatic divide", `"quota_per_unit":3,"price":2`, "divide", nil, "0.6666666666666667", "multiply", "2"},
		{"automatic multiply", `"quota_per_unit":3,"price":2`, "multiply", nil, "0.1666666666666667", "divide", "2"},
		{"manual divide takes priority", `"quota_per_unit":3,"price":2`, "divide", &manual, "0.0666666666666667", "divide", "5"},
		{"manual multiply takes priority", `"quota_per_unit":3,"price":2`, "multiply", &manual, "1.6666666666666667", "multiply", "5"},
		{"no price or configured multiplier", `"quota_per_unit":3`, "", nil, "0.3333333333333333", "divide", "1"},
		{"no quota per unit", `"price":2`, "divide", nil, "1", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			statusReads := 0
			cfg := &UpMonChannelConfig{
				SiteURL: "https://newapi.test", Timezone: "UTC",
				RechargeMultiplierDecimal: tt.configured, RechargeMultiplierMode: tt.mode,
				HTTPClient: &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					var data string
					switch r.URL.Path {
					case "/api/status":
						statusReads++
						data = tt.status
					case "/api/log/self/stat":
						data = `"quota":1`
					case "/api/user/self":
						data = `"used_quota":3`
					default:
						t.Fatalf("unexpected request %s", r.URL.Path)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{` + data + "}}"))}, nil
				})},
			}
			c := &upMonNewAPIConnector{}
			ctx := context.Background()
			session := &UpMonSession{}
			out, err := c.GetCosts(ctx, cfg, session)
			require.NoError(t, err)
			require.Equal(t, "1", out.TodayRaw.String())
			require.Equal(t, "3", out.TotalRaw.String())
			require.Equal(t, tt.want, out.TodayCostDecimal.String())
			if tt.effective == "" {
				require.Equal(t, "quota", out.Currency)
				require.Nil(t, out.Conversion)
			} else {
				require.Equal(t, "USD", out.Currency)
				require.Equal(t, tt.effective, out.Conversion.Mode)
				require.Equal(t, tt.multiplier, out.Conversion.Multiplier.String())
				require.Equal(t, "3", out.Conversion.QuotaPerUnit.String())
			}
			require.Equal(t, out.TotalCostDecimal.String(), out.Conversion.Normalize(out.TotalRaw).String())
			raw, err := c.RawDayCost(ctx, cfg, session, "2026-12-27")
			require.NoError(t, err)
			require.Equal(t, tt.want, out.Conversion.Normalize(raw).String())
			require.Equal(t, 1, statusReads)
		})
	}
}

func TestUpMonNewAPIRawDayCostUsesLocalMidnights(t *testing.T) {
	for _, tt := range []struct{ tz, day, start, end string }{
		{"America/New_York", "2026-03-08", "2026-03-08T05:00:00Z", "2026-03-09T03:59:59Z"},
		{"America/New_York", "2026-11-01", "2026-11-01T04:00:00Z", "2026-11-02T04:59:59Z"},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z", "2018-11-05T01:59:59Z"},
	} {
		t.Run(tt.tz+"/"+tt.day, func(t *testing.T) {
			start, err := time.Parse(time.RFC3339, tt.start)
			require.NoError(t, err)
			end, err := time.Parse(time.RFC3339, tt.end)
			require.NoError(t, err)
			cfg := &UpMonChannelConfig{SiteURL: "https://newapi.test", Timezone: tt.tz, HTTPClient: &http.Client{
				Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodGet, r.Method)
					require.Equal(t, "/api/log/self/stat", r.URL.Path)
					require.Equal(t, "Bearer session-token", r.Header.Get("Authorization"))
					q := r.URL.Query()
					require.Equal(t, "0", q.Get("type"))
					require.Empty(t, q.Get("token_name"))
					require.Equal(t, strconv.FormatInt(start.Unix(), 10), q.Get("start_timestamp"))
					require.Equal(t, strconv.FormatInt(end.Unix(), 10), q.Get("end_timestamp"))
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{"quota":0}}`))}, nil
				}),
			}}
			raw, err := (&upMonNewAPIConnector{}).RawDayCost(context.Background(), cfg, &UpMonSession{AccessToken: "session-token"}, tt.day)
			require.NoError(t, err)
			require.NotNil(t, raw)
			require.True(t, raw.IsZero())
		})
	}
}

func TestUpMonRawDayCostRejectsInvalidData(t *testing.T) {
	for _, typ := range []UpMonChannelType{UpMonTypeSub2API, UpMonTypeNewAPI} {
		t.Run(string(typ), func(t *testing.T) {
			reader, err := UpMonConnectorFor(typ)
			require.NoError(t, err)
			raw := reader.(interface {
				RawDayCost(context.Context, *UpMonChannelConfig, *UpMonSession, string) (*decimal.Decimal, error)
			})
			cfg := &UpMonChannelConfig{SiteURL: "https://upstream.test", Timezone: "Pacific/Apia"}
			ctx := context.Background()
			const day = "2026-12-27"
			status, data := http.StatusOK, "{}"
			hits := 0
			cfg.HTTPClient = &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				hits++
				if typ == UpMonTypeSub2API {
					require.Equal(t, "/api/v1/usage/stats", r.URL.Path)
					q := r.URL.Query()
					require.Equal(t, day, q.Get("start_date"))
					require.Equal(t, day, q.Get("end_date"))
					require.Equal(t, cfg.Timezone, q.Get("timezone"))
				} else {
					require.Equal(t, "/api/log/self/stat", r.URL.Path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"code":0,"success":true,"data":` + data + "}"))}, nil
			})}
			badDates := []string{"", "2026-02-30"}
			if typ == UpMonTypeNewAPI {
				badDates = append(badDates, "2011-12-30") // Samoa skipped this date in Pacific/Apia.
			}
			for _, badDay := range badDates {
				amount, err := raw.RawDayCost(ctx, cfg, nil, badDay)
				require.Nil(t, amount)
				require.Equal(t, UpMonErrOutOfRange, UpMonErrorKindOf(err))
			}
			require.Zero(t, hits)
			amount, err := raw.RawDayCost(ctx, cfg, nil, day)
			require.Nil(t, amount)
			require.Equal(t, UpMonErrMissingField, UpMonErrorKindOf(err))
			status = http.StatusServiceUnavailable
			amount, err = raw.RawDayCost(ctx, cfg, nil, day)
			require.Nil(t, amount)
			require.Equal(t, UpMonErrUpstream5xx, UpMonErrorKindOf(err))
		})
	}
}

func TestUpMonSub2RawCostsAndKeyDebits(t *testing.T) {
	const raw = "0.1234567890123456789"
	const yesterday = "2026-12-27"
	const today = "2026-12-28"
	ctx := context.Background()
	var requests []string
	cfg := &UpMonChannelConfig{SiteURL: "https://sub2api.test", BusinessDay: today, Timezone: "Asia/Shanghai", HTTPClient: &http.Client{
		Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.URL.Path)
			data := `"total_actual_cost":` + raw
			if r.URL.Path == "/api/v1/usage/stats" {
				q := r.URL.Query()
				require.Equal(t, q.Get("start_date"), q.Get("end_date"))
				require.Equal(t, "Asia/Shanghai", q.Get("timezone"))
			}
			status := http.StatusOK
			if r.URL.Path == upMonSub2CheckoutInfoPath {
				status = http.StatusNotFound
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{` + data + "}}"))}, nil
		}),
	}}
	c := &upMonSub2APIConnector{}
	session := &UpMonSession{}
	amount, err := c.RawDayCost(ctx, cfg, session, yesterday)
	require.NoError(t, err)
	require.Equal(t, raw, amount.String())
	require.Equal(t, []string{"/api/v1/usage/stats"}, requests)
	read, err := c.GetCosts(ctx, cfg, session)
	require.NoError(t, err)
	require.Equal(t, raw, read.TodayRaw.String())
	require.Equal(t, raw, read.TotalRaw.String())
	require.True(t, read.Unverified)
	require.Nil(t, read.Conversion)
	multiplier := decimal.NewFromInt(3)
	cfg.RechargeMultiplierDecimal = &multiplier
	read, err = c.GetCosts(ctx, cfg, session)
	require.NoError(t, err)
	require.NotNil(t, read.Conversion)
	require.Equal(t, "0.0411522630041152", read.TodayCostDecimal.String())
	require.Equal(t, read.TodayCostDecimal.String(), read.Conversion.Normalize(amount).String())
	key, err := c.GetKeyDebit(ctx, cfg, session, 12, yesterday, yesterday, cfg.Timezone)
	require.NoError(t, err)
	require.Equal(t, raw, key.RawAmount.String())
	require.Equal(t, raw, key.AmountDecimal.String())
	encoded, err := json.Marshal(read)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "TodayRaw")
	require.NotContains(t, string(encoded), "TotalRaw")
	require.NotContains(t, string(encoded), "Conversion")
}

func TestUpMonNewAPIKeyDebitRetainsVerifiedNameAndRawQuota(t *testing.T) {
	const day = "2026-03-08"
	cfg := &UpMonChannelConfig{SiteURL: "https://newapi.test", Timezone: "America/New_York", HTTPClient: &http.Client{
		Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var data string
			status := http.StatusOK
			switch r.URL.Path {
			case "/api/token/":
				data = `{"page":1,"total":1,"items":[{"id":12,"name":"billing key"}]}`
			case "/api/log/self/stat":
				require.Equal(t, "2", r.URL.Query().Get("type"))
				require.Equal(t, "billing key", r.URL.Query().Get("token_name"))
				data = `{"quota":9007199254740993}`
			case "/api/status":
				status, data = http.StatusNotFound, "null"
			default:
				t.Fatalf("unexpected request %s", r.URL.Path)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":` + data + "}"))}, nil
		}),
	}}
	key, err := (&upMonNewAPIConnector{}).GetKeyDebit(context.Background(), cfg, &UpMonSession{AccessToken: "session-token"}, 12, day, day, cfg.Timezone)
	require.NoError(t, err)
	require.Nil(t, key.Amount)
	require.Contains(t, key.Reason, "quota unit conversion")
	require.Equal(t, "billing key", key.TokenName)
	require.Equal(t, "9007199254740993", key.RawAmount.String())
	encoded, err := json.Marshal(key)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "TokenName")
	require.NotContains(t, string(encoded), "RawAmount")
}

func TestUpMonCheckDayBoundaries(t *testing.T) {
	for _, tt := range []struct {
		kind            UpMonChannelType
		tz, today, want string
	}{
		{UpMonTypeNewAPI, "America/New_York", "2026-11-02", "2026-11-01"},
		{UpMonTypeSub2API, "Asia/Shanghai", "2027-01-01", "2026-12-31"},
		{UpMonTypeSub2API, "Africa/Cairo", "2026-04-25", ""},
		{UpMonTypeNewAPI, "Africa/Cairo", "2026-04-25", "2026-04-24"},
		{UpMonTypeNewAPI, "America/St_Johns", "2010-11-07", ""},
		{UpMonTypeNewAPI, "America/St_Johns", "2010-11-08", ""},
		{UpMonTypeNewAPI, "Local", "2026-12-29", ""},
	} {
		cfg := &UpMonChannelConfig{Type: tt.kind, Timezone: tt.tz, BusinessDay: tt.today}
		require.Equal(t, tt.want, upMonCheckDay(cfg), "%s %s %s", tt.kind, tt.tz, tt.today)
	}
}

func TestUpMonCheckPreviousDayNewAPI(t *testing.T) {
	const day = "2026-12-28"
	var keys []string
	cfg := &UpMonChannelConfig{Type: UpMonTypeNewAPI, SiteURL: "https://newapi.test", Timezone: "Asia/Shanghai", BusinessDay: "2026-12-29", HTTPClient: &http.Client{
		Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var data string
			status := http.StatusOK
			switch r.URL.Path {
			case "/api/token/":
				data = `{"total":5,"items":[{"id":1,"name":"a"},{"id":2,"name":"b"},{"id":3,"name":"c"},{"id":4,"name":"d"},{"id":5,"name":"e"}]}`
			case "/api/log/self/stat":
				name := r.URL.Query().Get("token_name")
				keys = append(keys, name)
				switch name {
				case "":
					data = `{"quota":250}`
				case "a":
					data = `{"quota":0}`
				case "b":
					data = `{"quota":150}`
				case "d":
					status = http.StatusTooManyRequests
				default:
					t.Fatal("query after rate limit")
				}
			default:
				t.Fatalf("unexpected historical read %s", r.URL.Path)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":` + data + "}"))}, nil
		}),
	}}
	unit := decimal.NewFromInt(100)
	basis := UpMonDebitBasis{ChannelRevision: 3, Raw: decimal.NewFromInt(100), Conversion: UpMonCostConversion{Multiplier: decimal.NewFromInt(2), Mode: "multiply", QuotaPerUnit: &unit}}
	checks := []UpMonDayCheck{{Day: day, Basis: basis}}
	for i, name := range []string{"a", "b", "renamed", "d", "e"} {
		basis.TokenNameHash = upMonSHA256Hex(name)
		checks = append(checks, UpMonDayCheck{Day: day, Basis: basis, RemoteKeyID: int64(i + 1)})
	}
	r := UpMonRefreshResult{ChannelRevision: 3, ChannelType: string(cfg.Type), CostsError: "today's status unavailable"}
	r.checkPreviousDay(withUpMonReads(context.Background()), &upMonNewAPIConnector{}, cfg, &UpMonSession{AccessToken: "session-token"}, checks)
	require.Equal(t, []string{"", "a", "b", "d"}, keys)
	require.Len(t, r.ClosedDebits, 2)
	require.Zero(t, r.ClosedDebits[0].Check.RemoteKeyID)
	require.Equal(t, "5", r.ClosedDebits[0].Amount.String())
	require.EqualValues(t, 2, r.ClosedDebits[1].Check.RemoteKeyID)
	require.Equal(t, "3", r.ClosedDebits[1].Amount.String())
	require.False(t, r.LoginFailed)
	require.Equal(t, "today's status unavailable", r.CostsError)
	encoded, err := json.Marshal(r)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "token_name_hash")
}

func TestUpMonNewAPIRefreshSharesKeyInventoryAndPinsUsageWindow(t *testing.T) {
	const day = "2026-12-29"
	const yesterday = "2026-12-28"
	now := time.Date(2026, 12, 29, 2, 31, 0, 0, time.UTC)
	start := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	pages, statusHits := 0, 0
	var windows, names []string
	cfg := UpMonChannelConfig{Type: UpMonTypeNewAPI, SiteURL: "https://newapi.test", Timezone: "UTC", CredentialMode: "token", Password: "dashboard-pat", Username: "1"}
	cfg.HTTPClient = &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		var data string
		switch r.URL.Path {
		case "/api/user/self":
			data = `{"id":1,"quota":100,"used_quota":400,"group":"default"}`
		case "/api/user/self/groups":
			data = `{"default":{"ratio":1}}`
		case "/api/status":
			statusHits++
			data = `{"quota_per_unit":10,"price":2}`
		case "/api/token/":
			pages++
			require.Equal(t, "Bearer dashboard-pat", r.Header.Get("Authorization"))
			require.Equal(t, "1", r.Header.Get("New-Api-User"))
			switch q.Get("p") {
			case "1":
				data = `{"page":1,"total":4,"items":[{"id":1,"name":"alpha"},{"id":2,"name":"duplicate"}]}`
			case "2":
				data = `{"page":2,"total":4,"items":[{"id":3,"name":"duplicate"},{"id":4,"name":"beta","group":"custom"}]}`
			default:
				t.Fatalf("unexpected page %s", q.Get("p"))
			}
		case "/api/log/self/stat":
			require.Equal(t, "Bearer dashboard-pat", r.Header.Get("Authorization"))
			windows = append(windows, q.Get("start_timestamp")+"/"+q.Get("end_timestamp"))
			names = append(names, q.Get("token_name"))
			data = `{"quota":30}`
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":` + data + "}"))}, nil
	})}
	unit := decimal.NewFromInt(100)
	basis := UpMonDebitBasis{
		ChannelRevision: 3, Raw: decimal.NewFromInt(20), TokenNameHash: upMonSHA256Hex("alpha"),
		Conversion: UpMonCostConversion{Multiplier: decimal.NewFromInt(2), Mode: "multiply", QuotaPerUnit: &unit},
	}
	service := &UpMonRefreshService{Now: func() time.Time { return now }, ComponentConcurrency: 1}
	result := service.collect(context.Background(), &UpMonRefreshChannel{
		Config: cfg, ChannelRevision: 3, BoundRemoteIDs: []int64{1, 2, 4, 99}, IgnoreAnnouncements: true,
		DayChecks: []UpMonDayCheck{{Day: yesterday, Basis: basis, RemoteKeyID: 1}},
	}, "test")
	require.Equal(t, 2, pages)
	require.Equal(t, 1, statusHits)
	require.Len(t, result.KeyReferences, 4)
	require.Equal(t, "name:default", result.KeyReferences[0].GroupKey)
	require.Equal(t, "name:custom", result.KeyReferences[3].GroupKey)
	require.Equal(t, []string{"alpha", "beta", "", "alpha"}, names)
	todayWindow := strconv.FormatInt(start.Unix(), 10) + "/" + strconv.FormatInt(now.Unix(), 10)
	yesterdayWindow := strconv.FormatInt(start.AddDate(0, 0, -1).Unix(), 10) + "/" + strconv.FormatInt(start.Unix()-1, 10)
	require.Equal(t, []string{todayWindow, todayWindow, todayWindow, yesterdayWindow}, windows)
	require.Len(t, result.KeyDebits, 2)
	require.Equal(t, day, result.KeyDebits[0].EndDate)
	require.Equal(t, "6", result.KeyDebits[0].AmountDecimal.String())
	require.Equal(t, "6", result.Costs.TodayCostDecimal.String())
	require.Len(t, result.ClosedDebits, 1)
	require.Equal(t, "0.6", result.ClosedDebits[0].Amount.String())
}

func TestUpMonSub2DayCloseStopsOnRejectedSession(t *testing.T) {
	const day = "2026-12-28"
	var ids []string
	cfg := &UpMonChannelConfig{Type: UpMonTypeSub2API, SiteURL: "https://sub2api.test", Timezone: "UTC", BusinessDay: "2026-12-29"}
	cfg.HTTPClient = &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "/api/v1/usage/stats", r.URL.Path)
		require.Equal(t, day, r.URL.Query().Get("start_date"))
		ids = append(ids, r.URL.Query().Get("api_key_id"))
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"code":401}`))}, nil
	})}
	basis := UpMonDebitBasis{ChannelRevision: 3}
	r := UpMonRefreshResult{ChannelRevision: 3}
	r.checkPreviousDay(context.Background(), &upMonSub2APIConnector{}, cfg, &UpMonSession{AccessToken: "session-token"}, []UpMonDayCheck{
		{Day: day, Basis: basis, RemoteKeyID: 1},
		{Day: day, Basis: basis, RemoteKeyID: 2},
	})
	require.Equal(t, []string{"1"}, ids)
	require.Empty(t, r.ClosedDebits)
}
