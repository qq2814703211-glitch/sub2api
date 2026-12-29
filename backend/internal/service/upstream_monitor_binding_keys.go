package service

import (
	"context"
	"errors"
	"slices"
	"time"
)

const upMonBindingKeysTimeout = 8 * time.Second

type upMonBindingKeysStore interface {
	LoadBindingKeysChannel(ctx context.Context, channelID uint) (*UpMonRefreshChannel, error)
	PersistBindingKeys(ctx context.Context, channelID uint, revision int64, owner string, refs []UpMonKeyReference, observedAt time.Time) error
}

// RefreshBindingKeys updates the masked Key catalog for the account editor.
func (s *UpMonRefreshService) RefreshBindingKeys(ctx context.Context, channelID uint) error {
	if s == nil {
		return newUpMonError(UpMonErrUnavailable, 0, "binding Key refresh is not configured")
	}
	store, ok := s.Store.(upMonBindingKeysStore)
	if !ok {
		return newUpMonError(UpMonErrUnavailable, 0, "binding Key refresh store is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, min(upMonBindingKeysTimeout, s.leaseTTL()))
	defer cancel()
	err := s.refreshBindingKeys(withUpMonReads(ctx), store, channelID)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return upMonTransportError(ctx, "", ctx.Err())
	}
	var classified *UpMonError
	if errors.As(err, &classified) && classified != nil {
		return classified
	}
	return newUpMonError(UpMonErrUnavailable, 0, "binding Key refresh unavailable")
}

func (s *UpMonRefreshService) refreshBindingKeys(ctx context.Context, store upMonBindingKeysStore, channelID uint) error {
	owner, generation, release, err := s.acquireChannelLease(ctx, channelID)
	if err != nil {
		return err
	}
	if release == nil {
		return newUpMonError(UpMonErrUnavailable, 0, "channel refresh already running")
	}
	defer release()
	target, err := store.LoadBindingKeysChannel(ctx, channelID)
	if err != nil {
		return err
	}
	if target == nil {
		return newUpMonError(UpMonErrNotFound, 0, "channel not found")
	}
	if target.AutoRefreshPaused || target.CredentialState == "missing" || target.CredentialState == "needs_reauth" {
		return newUpMonError(UpMonErrLoginFailed, 0, "upstream credentials require attention")
	}
	if generation > 0 {
		target.Generation = generation
	}
	attemptedAt := s.now()
	cfg := target.Config
	cfg.Now = func() time.Time { return attemptedAt }
	conn, err := s.connectorFor(cfg.Type)
	if err != nil {
		return err
	}
	reader, ok := conn.(upMonKeyReader)
	if !ok {
		return newUpMonError(UpMonErrUnavailable, 0, "upstream does not support listing Keys")
	}
	session, refreshed, _, err := s.refreshSession(ctx, conn, &cfg, target, owner)
	if err != nil {
		return err
	}
	// Reuse a successful login even if this channel's Key catalog later fails.
	if err := ctx.Err(); err != nil {
		return err
	}
	if refreshed {
		s.rememberSession(target, attemptedAt, session, false)
	}
	refs, err := reader.listKeyReferences(ctx, &cfg, session)
	if err != nil {
		return err
	}
	if cfg.Type == UpMonTypeNewAPI && slices.ContainsFunc(refs, func(ref UpMonKeyReference) bool { return ref.GroupKey == "" }) {
		// Login or session verification may already have read the account.
		data, err := upMonNewAPIGetJSON(ctx, upMonHTTPClient(&cfg), cfg.siteURL(), "/api/user/self", session)
		if err != nil {
			return err
		}
		if !applyUpMonNewAPIAccountGroup(refs, data) {
			return newUpMonError(UpMonErrInvalidResponse, 0, "invalid NewAPI account data")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.PersistBindingKeys(ctx, channelID, target.ChannelRevision, owner, refs, attemptedAt)
}
