package usagestats

// AccountStats 账号使用统计
//
// cost: 账号口径费用（使用 total_cost * account_rate_multiplier）
// standard_cost: 标准费用（使用 total_cost，不含倍率）
// user_cost: 用户/API Key 口径费用（使用 actual_cost，受分组倍率影响）
type AccountStats struct {
	Requests     int64   `json:"requests"`
	Tokens       int64   `json:"tokens"`
	Cost         float64 `json:"cost"`
	StandardCost float64 `json:"standard_cost"`
	UserCost     float64 `json:"user_cost"`
}

const (
	AccountCostSourceRequestSnapshot      = "request_snapshot"
	AccountCostSourceUpstreamKey          = "upstream_key"
	AccountCostSourceUpstreamKeyEstimated = "upstream_key_estimated"
	AccountCostSourceMixed                = "mixed"
)

// AccountDayKeyCost is a daily debit in USD. Presence distinguishes a known
// zero from a day whose Key cost is unavailable.
type AccountDayKeyCost struct {
	Amount    float64
	Estimated bool
}

func (c AccountDayKeyCost) Source() string {
	if c.Estimated {
		return AccountCostSourceUpstreamKeyEstimated
	}
	return AccountCostSourceUpstreamKey
}
