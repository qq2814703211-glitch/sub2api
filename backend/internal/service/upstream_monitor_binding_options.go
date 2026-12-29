package service

import (
	"context"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Return only the fields needed by the account editor.
type UpMonBindingChannel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type UpMonBindingKey struct {
	UpMonAdminRemoteKey
	GroupKey string `json:"group_key,omitempty"`
	GroupID  int64  `json:"group_id,omitempty"`
}

type UpMonBindingGroup struct {
	GroupID               int64            `json:"group_id"`
	Name                  string           `json:"name"`
	Status                string           `json:"status"`
	Pinned                bool             `json:"pinned"`
	Revision              int64            `json:"revision"`
	EffectiveBaseRatio    *decimal.Decimal `json:"effective_base_ratio,omitempty"`
	AccountRateMultiplier *float64         `json:"account_rate_multiplier"`
}

type UpMonBindingOptions struct {
	ChannelID       int64               `json:"channel_id"`
	ChannelRevision int64               `json:"channel_revision"`
	Keys            []UpMonBindingKey   `json:"keys"`
	Groups          []UpMonBindingGroup `json:"groups"`
	Cached          bool                `json:"cached"`
	ObservedAt      *time.Time          `json:"observed_at,omitempty"`
	Reason          UpMonErrorKind      `json:"reason,omitempty"`
}

type upMonBindingCatalogReader interface {
	ReadBindingCatalog(context.Context, int64) (*UpMonBindingOptions, error)
}

func (s *UpMonAdminService) BindingChannels(ctx context.Context) ([]UpMonBindingChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, ErrUpstreamMonitorBindingUnavailable
	}
	channels, err := s.Repo.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UpMonBindingChannel, 0, len(channels))
	for _, channel := range channels {
		name := strings.TrimSpace(channel.DisplayName)
		if name == "" {
			name = channel.Name
		}
		out = append(out, UpMonBindingChannel{ID: channel.ID, Name: name})
	}
	return out, nil
}

func (s *UpMonAdminService) BindingOptions(ctx context.Context, channelID int64) (*UpMonBindingOptions, error) {
	if s == nil || s.Repo == nil {
		return nil, ErrUpstreamMonitorBindingUnavailable
	}
	reader, ok := s.Repo.(upMonBindingCatalogReader)
	if !ok {
		return nil, ErrUpstreamMonitorBindingUnavailable
	}
	if _, err := s.Repo.GetChannel(ctx, channelID); err != nil {
		return nil, err
	}
	// A failed or incomplete enumeration leaves the last complete directory
	// available. Do not send upstream error text to the account editor.
	refreshErr := s.Refresh.RefreshBindingKeys(ctx, uint(channelID))
	options, err := reader.ReadBindingCatalog(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if refreshErr != nil {
		options.Cached = true
		options.Reason = UpMonErrorKindOf(refreshErr)
	}
	return options, nil
}
