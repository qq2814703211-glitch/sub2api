package repository

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ReadBindingCatalog reads the account editor's key, group and channel
// revisions from the same snapshot. The monitor's display filters do not
// restrict which active groups are eligible for binding.
func (a *UpMonAdminRepositoryAdapter) ReadBindingCatalog(ctx context.Context, channelID int64) (*service.UpMonBindingOptions, error) {
	db, ok := a.Upmon.db.(upmonBeginner)
	if !ok {
		return nil, service.ErrUpstreamMonitorBindingUnavailable
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	repo := a.Upmon.withDB(tx)
	channel, err := repo.GetChannel(ctx, channelID)
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	groups, err := repo.ListGroupsByChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	keys, err := repo.ListRemoteKeysByChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	options := &service.UpMonBindingOptions{
		ChannelID: channel.ID, ChannelRevision: channel.Revision,
		Groups: make([]service.UpMonBindingGroup, 0, len(groups)),
		Keys:   make([]service.UpMonBindingKey, 0, len(keys)),
	}
	groupIDs := make(map[string]int64, len(groups))
	for _, group := range groups {
		if group.Status != UpmonGroupStatusActive {
			continue
		}
		view := service.UpMonBindingGroup{
			GroupID: group.ID, Name: group.Name, Status: group.Status, Pinned: group.Pinned,
			Revision: group.Revision, EffectiveBaseRatio: group.EffectiveBaseRatio,
		}
		rate, anomaly := service.UpMonBindingAccountRate(group.EffectiveBaseRatio, group.RateSource, channel.RechargeMultiplier, channel.RechargeMultiplierMode)
		if anomaly == "" {
			view.AccountRateMultiplier = &rate
		}
		options.Groups = append(options.Groups, view)
		groupIDs[group.StableKey] = group.ID
	}
	for _, key := range keys {
		if key.Status != "active" {
			continue
		}
		groupKey := key.GroupStableKey
		if strings.HasPrefix(key.SourceKey, service.UpMonProbeSource+":") {
			groupKey = "name:" + key.Name
		} else if key.LastSeenAt != nil && (options.ObservedAt == nil || key.LastSeenAt.After(*options.ObservedAt)) {
			options.ObservedAt = key.LastSeenAt
		}
		view := service.UpMonBindingKey{
			UpMonAdminRemoteKey: service.UpMonAdminRemoteKey{
				ID: key.ID, ChannelID: key.ChannelID, Name: key.Name, MaskedRef: key.MaskedRef, Status: key.Status,
			},
			GroupKey: groupKey,
		}
		if groupKey != "" && groupKey != "name:auto" {
			view.GroupID = groupIDs[groupKey]
		}
		options.Keys = append(options.Keys, view)
	}
	return options, nil
}
