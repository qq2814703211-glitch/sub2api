package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/shopspring/decimal"
)

const UpMonProbeSource = "billing_probe"

// One slot handles this page. Leave room in the cycle for the database work
// even when both requests for each target use the full ten seconds.
const upMonKeyProbeMaxPerCycle = 2

// UpMonProbeKeySource is the local source reference for the explicitly bound key.
func UpMonProbeKeySource(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return UpMonProbeSource + ":" + hex.EncodeToString(sum[:])
}

// UpMonProbeTarget describes an active binding to a local API key mirror.
type UpMonProbeTarget struct {
	AccountID, BindingID, ChannelID, GroupID, KeyID int64
	ChannelRevision                                 int64
	SiteURL, GroupName, Timezone                    string
	KeySource                                       string `json:"-"`
	Rate                                            decimal.Decimal
}

type upMonKeyProbeRepository interface {
	ListDueUpMonKeyProbes(context.Context, time.Time, int) ([]UpMonProbeTarget, error)
	RecordUpMonKeyProbe(context.Context, UpMonProbeTarget, time.Time, map[string]decimal.Decimal) error
}

func (s *UpstreamBillingProbeService) runDueUpMonKeyProbes(ctx context.Context, now, deadline time.Time) {
	repo, ok := s.accountRepo.(upMonKeyProbeRepository)
	if !ok {
		return
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	targets, err := repo.ListDueUpMonKeyProbes(ctx, now.UTC(), upMonKeyProbeMaxPerCycle)
	if err != nil {
		if ctx.Err() == nil {
			logger.LegacyPrintf("service.upstream_billing_probe", "monitor_key_probe_list_failed")
		}
		return
	}
	for _, target := range targets[:min(len(targets), upMonKeyProbeMaxPerCycle)] {
		if ctx.Err() != nil {
			return
		}
		s.probeUpMonKey(ctx, repo, target)
	}
}

func (s *UpstreamBillingProbeService) probeUpMonKey(ctx context.Context, repo upMonKeyProbeRepository, target UpMonProbeTarget) {
	select {
	case s.probeSlots <- struct{}{}:
		defer func() { <-s.probeSlots }()
	case <-ctx.Done():
		return
	}
	if target.Timezone == "" || target.Timezone == "Local" {
		return
	}
	location, err := time.LoadLocation(target.Timezone)
	if err != nil {
		return
	}
	account, err := s.accountRepo.GetByID(ctx, target.AccountID)
	if err != nil || !matchesUpMonProbeTarget(account, target) {
		return
	}
	started := s.currentTime().In(location)
	today := started.Format(time.DateOnly)
	yesterday := started.AddDate(0, 0, -1).Format(time.DateOnly)
	billing, err := s.fetchBilling(ctx, account, true, started)
	if err != nil || !matchesUpMonKeyBilling(billing.body, target) {
		return
	}
	current, err := s.accountRepo.GetByID(ctx, target.AccountID)
	if err != nil || !matchesUpMonProbeTarget(current, target) || current.Platform != account.Platform ||
		s.currentTime().In(location).Format(time.DateOnly) != today {
		return
	}
	usage, err := s.fetchUpstreamBillingEndpoint(ctx, current, "/v1/usage", url.Values{
		"days": {"2"}, "timezone": {target.Timezone},
	}, started)
	if err != nil {
		return
	}
	days := parseUpMonKeyProbeDays(usage.body, today, yesterday)
	if days == nil {
		return
	}
	current, err = s.accountRepo.GetByID(ctx, target.AccountID)
	if err != nil || !matchesUpMonProbeTarget(current, target) || current.Platform != account.Platform {
		return
	}
	at := s.currentTime().UTC()
	if at.In(location).Format(time.DateOnly) != today || ctx.Err() != nil {
		return
	}
	if err := repo.RecordUpMonKeyProbe(ctx, target, at, days); err != nil && ctx.Err() == nil {
		logger.LegacyPrintf("service.upstream_billing_probe", "monitor_key_probe_record_failed: account_id=%d", target.AccountID)
	}
}

func matchesUpMonProbeTarget(account *Account, target UpMonProbeTarget) bool {
	if !UpMonProbeAccountMatches(account, target.SiteURL, target.KeySource) || account.ID != target.AccountID {
		return false
	}
	binding := account.UpstreamMonitorBinding
	return binding != nil && binding.BindingID == target.BindingID && binding.ChannelID == target.ChannelID &&
		binding.GroupID == target.GroupID && binding.RemoteKeyID != nil && *binding.RemoteKeyID == target.KeyID &&
		binding.BaseRateSource == UpMonProbeSource && binding.GroupName == target.GroupName && binding.Anomaly == ""
}

// UpMonProbeAccountMatches verifies the account can use the explicitly bound key and site.
func UpMonProbeAccountMatches(account *Account, siteURL, keySource string) bool {
	if !isUpstreamBillingProbeAccount(account) || !account.IsActive() || !upstreamBillingProbeEnabled(account) {
		return false
	}
	apiKey, _ := account.Credentials["api_key"].(string)
	return apiKey != "" && strings.TrimSpace(apiKey) == apiKey && UpMonProbeKeySource(apiKey) == keySource &&
		UpMonProbeSiteMatches(siteURL, account.GetCredential("base_url")) &&
		UpMonProbeSiteMatches(siteURL, upstreamBillingProbeBaseURL(account))
}

// UpMonProbeSiteMatches compares explicit HTTPS site URLs. A bare origin and its
// /v1 base reach the same API; the authority, including any port, must match.
func UpMonProbeSiteMatches(siteURL, baseURL string) bool {
	site := upMonProbeAuthority(siteURL)
	return site != "" && strings.EqualFold(site, upMonProbeAuthority(baseURL))
}

func upMonProbeAuthority(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.ForceQuery ||
		u.RawQuery != "" || strings.Contains(raw, "#") || u.RawPath != "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	if port := u.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number <= 0 || number > 65535 {
			return ""
		}
	}
	path := strings.TrimSuffix(u.Path, "/")
	if path != "" && path != "/v1" {
		return ""
	}
	return u.Host
}

func matchesUpMonKeyBilling(body []byte, target UpMonProbeTarget) bool {
	if _, err := parseUpstreamBillingProbeResponse(body); err != nil || !utf8.Valid(body) {
		return false
	}
	var proof struct {
		Name string          `json:"group_name"`
		Rate json.RawMessage `json:"resolved_rate_multiplier"`
	}
	if json.Unmarshal(body, &proof) != nil || proof.Name == "" || proof.Name != target.GroupName {
		return false
	}
	value, ok := upMonProbeNumber(string(proof.Rate))
	return ok && value.Equal(target.Rate)
}

type upMonProbeUsageTotal struct {
	ActualCost json.RawMessage `json:"actual_cost"`
	Requests   *int64          `json:"requests"`
}

func parseUpMonKeyProbeDays(body []byte, today, yesterday string) map[string]decimal.Decimal {
	var usage struct {
		IsValid bool   `json:"isValid"`
		Mode    string `json:"mode"`
		Unit    string `json:"unit"`
		Daily   []struct {
			Date string `json:"date"`
			upMonProbeUsageTotal
		} `json:"daily_usage"`
		Usage struct {
			Today upMonProbeUsageTotal `json:"today"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &usage) != nil || !usage.IsValid || usage.Unit != "USD" || usage.Daily == nil {
		return nil
	}
	if usage.Mode != "unrestricted" && usage.Mode != "quota_limited" {
		return nil
	}
	days := make(map[string]decimal.Decimal, 2)
	for _, day := range usage.Daily {
		amount, ok := upMonProbeNumber(string(day.ActualCost))
		_, duplicate := days[day.Date]
		if (day.Date != today && day.Date != yesterday) || duplicate || !ok || day.Requests == nil || *day.Requests < 0 {
			return nil
		}
		days[day.Date] = amount
	}
	if _, ok := days[today]; !ok {
		summary := usage.Usage.Today
		amount, ok := upMonProbeNumber(string(summary.ActualCost))
		if !ok || !amount.IsZero() || summary.Requests == nil || *summary.Requests != 0 {
			return nil
		}
		days[today] = decimal.Zero
	}
	return days
}

// Upstream numbers are JSON float64 fields. Preserve their wire decimal value
// while bounding exponents before arithmetic on upstream-controlled data.
func upMonProbeNumber(raw string) (decimal.Decimal, bool) {
	if len(raw) == 0 || len(raw) > 64 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return decimal.Zero, false
	}
	value, err := decimal.NewFromString(raw)
	if err != nil || value.IsNegative() || value.Exponent() < -324 || value.Exponent() > 308 {
		return decimal.Zero, false
	}
	_, err = strconv.ParseFloat(raw, 64)
	return value, err == nil
}
