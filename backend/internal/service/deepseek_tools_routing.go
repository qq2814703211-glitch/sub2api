package service

import (
	"context"
	"sort"
	"strings"
)

type deepSeekToolRouteKey struct{}

// IsDeepSeekToolRequest identifies only the registered native tool endpoints.
func IsDeepSeekToolRequest(method, path string) bool {
	if method != "POST" {
		return false
	}
	switch path {
	case "/v1/tools/search", "/v1/tools/fetch", "/v1/tools/asr", "/v1/tools/ocr", "/v1/tools/tts":
		return true
	}
	return false
}

func deepSeekToolRouting(ctx context.Context) bool {
	b, _ := ctx.Value(deepSeekToolRouteKey{}).(bool)
	return b
}

// PrepareDeepSeekToolsRouting discovers candidate public models; these are hints,
// not authorization. The shared selector rechecks eligibility for the actual group.
func (s *OpenAIGatewayService) PrepareDeepSeekToolsRouting(ctx context.Context, key *APIKey, model string, defaults []string) (context.Context, []string, error) {
	ctx = context.WithValue(ctx, deepSeekToolRouteKey{}, true)
	if key == nil || key.GroupID == nil || key.Group == nil || key.Group.Platform != PlatformDeepseek {
		return ctx, nil, ErrNoAvailableAccounts
	}
	if model != "" {
		if !key.HasMultipleRoutes() && !groupAllowsRequestedModel(key.Group, model) {
			return ctx, nil, ErrNoAvailableAccounts
		}
		return ctx, []string{model}, nil
	}
	groups := s.keyRouteResolver()
	seen := map[string]bool{}
	var models []string
	for _, id := range key.CandidateGroupIDs() {
		if err := ctx.Err(); err != nil {
			return ctx, nil, err
		}
		group := key.Group
		if id != *key.GroupID {
			if groups.groups == nil {
				continue
			}
			g, e := groups.groups(ctx, id)
			if e != nil || g == nil || g.Platform != PlatformDeepseek {
				continue
			}
			group = g
		}
		accounts, err := s.listSchedulableAccounts(ctx, &id, PlatformDeepseek)
		if err != nil {
			return ctx, nil, err
		}
		var hints []string
		for i := range accounts {
			a := &accounts[i]
			if a.Platform != PlatformDeepseek || a.Type != AccountTypeAPIKey {
				continue
			}
			for name := range a.GetModelMapping() {
				hints = append(hints, name)
			}
		}
		hints = append(hints, group.ModelAllowlist.Models...)
		sort.Strings(hints)
		hints = append(hints, defaults...)
		for _, m := range hints {
			if m != "" && !strings.Contains(m, "*") && !seen[m] && groupAllowsRequestedModel(group, m) {
				seen[m] = true
				models = append(models, m)
			}
		}
	}
	if len(models) == 0 {
		return ctx, nil, ErrNoAvailableAccounts
	}
	return ctx, models, nil
}

// Use the same weighted text meter for input admission, reservation and settlement.
func DeepSeekToolTTSInputUnits(body []byte) int { return deepSeekToolTTSUnits(body) }
