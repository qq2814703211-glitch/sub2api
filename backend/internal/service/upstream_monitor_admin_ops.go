package service

import (
	"context"
	"strings"
	"time"
)

// Upstream-monitor admin operations (GloryCode 0.3.20, lane
// gc320-monitor-api-gap, round R15).
//
// These are the O/P-segment management endpoints the upstream-ops v0.0.12 main
// page exposes per channel card: credential write, login test, clear login
// info, announcements, rate-change history and subscription usage. They are a
// thin facade over the existing connector surface (UpMonConnector) and the
// existing storage rows — no second connector and no second money converter is
// introduced here.

// UpMonAdminCredentialStatus is the only shape the admin API returns for a
// channel's provider credential. The ciphertext is never part of it: callers
// learn whether a credential is usable (state/has_credential) and when it was
// wrapped, never the secret itself.
type UpMonAdminCredentialStatus struct {
	ChannelID      int64      `json:"channel_id"`
	CredentialMode string     `json:"credential_mode"`
	State          string     `json:"state"`
	HasCredential  bool       `json:"has_credential"`
	WrappedAt      *time.Time `json:"wrapped_at,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
	// Preserved is true when a write request omitted the secret or sent an
	// empty value: the stored credential was left untouched rather than cleared.
	Preserved bool `json:"preserved,omitempty"`
}

// UpMonAdminCredentialInput is the credential write payload.
//
// Credential nil (omitted) or blank keeps the stored credential. There is no
// implicit clear: clearing the provider secret is not part of this surface.
type UpMonAdminCredentialInput struct {
	Credential     *string
	CredentialMode *string
}

// UpMonAdminLoginSecret is the decrypted login material for one channel; it is
// only ever held inside the service to build an UpMonChannelConfig and is never
// serialized.
type UpMonAdminLoginSecret struct {
	ChannelID      int64
	Type           UpMonChannelType
	SiteURL        string
	Username       string
	Password       string
	Timezone       string
	CredentialMode string
	State          string
	HasCredential  bool
}

func (secret *UpMonAdminLoginSecret) config() *UpMonChannelConfig {
	return &UpMonChannelConfig{ID: uint(secret.ChannelID), Type: secret.Type, SiteURL: secret.SiteURL,
		Username: secret.Username, Password: secret.Password, CredentialMode: secret.CredentialMode, Timezone: secret.Timezone}
}

// UpMonAdminTestLoginResult is the outcome of a live login probe.
type UpMonAdminTestLoginResult struct {
	ChannelID       int64          `json:"channel_id"`
	OK              bool           `json:"ok"`
	Kind            UpMonErrorKind `json:"kind,omitempty"`
	Message         string         `json:"message,omitempty"`
	CredentialMode  string         `json:"credential_mode"`
	CredentialState string         `json:"credential_state"`
	ElapsedMS       int64          `json:"elapsed_ms"`
	SessionStored   bool           `json:"session_stored"`
}

// UpMonAdminClearLoginResult reports what clearing the login state removed.
type UpMonAdminClearLoginResult struct {
	ChannelID        int64    `json:"channel_id"`
	Cleared          []string `json:"cleared"`
	LastErrorCleared bool     `json:"last_error_cleared"`
	CredentialState  string   `json:"credential_state"`
	CredentialMode   string   `json:"credential_mode"`
}

// UpMonAdminAnnouncement is one upstream announcement as the admin API returns
// it. Announcements live in upmon_events (event_type=announcement, dedup_key
// announcement:<source_key>) exactly like imported ones, so a live fetch and an
// import never duplicate a row.
type UpMonAdminAnnouncement struct {
	ID              int64      `json:"id"`
	ChannelID       int64      `json:"channel_id"`
	ChannelName     *string    `json:"channel_name,omitempty"`
	SourceKey       string     `json:"source_key"`
	Title           string     `json:"title,omitempty"`
	Content         string     `json:"content"`
	Type            string     `json:"type,omitempty"`
	PublishedAt     *time.Time `json:"published_at,omitempty"`
	SourceUpdatedAt *time.Time `json:"source_updated_at,omitempty"`
	FirstSeenAt     *time.Time `json:"first_seen_at,omitempty"`
}

// UpMonAdminAnnouncementPage is the paginated announcements list.
type UpMonAdminAnnouncementPage struct {
	Items          []UpMonAdminAnnouncement `json:"items"`
	Total          int                      `json:"total"`
	Page           int                      `json:"page"`
	PageSize       int                      `json:"page_size"`
	Pages          int                      `json:"pages"`
	UpstreamState  string                   `json:"upstream_state,omitempty"`
	UpstreamReason string                   `json:"upstream_reason,omitempty"`
}

// UpMonAdminRateChange is one recorded group rate change. It is read from
// upmon_events where event_type=rate_changed (source rate_change_logs or a
// refresh diff); a channel with no recorded change answers an empty page.
type UpMonAdminRateChange struct {
	ID                 int64     `json:"id"`
	ChannelID          int64     `json:"channel_id"`
	ChannelName        *string   `json:"channel_name,omitempty"`
	ModelName          string    `json:"model_name"`
	OldRatio           *float64  `json:"old_ratio"`
	NewRatio           *float64  `json:"new_ratio"`
	OldCompletionRatio *float64  `json:"old_completion_ratio,omitempty"`
	NewCompletionRatio *float64  `json:"new_completion_ratio,omitempty"`
	ChangedAt          time.Time `json:"changed_at"`
}

// UpMonAdminRateChangePage is the paginated rate-change list.
type UpMonAdminRateChangePage struct {
	Items    []UpMonAdminRateChange `json:"items"`
	Total    int                    `json:"total"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"page_size"`
	Pages    int                    `json:"pages"`
}

// UpMonAdminSubscriptionUsage is one subscription's window usage.
type UpMonAdminSubscriptionUsage struct {
	ID            int64                     `json:"id"`
	GroupID       int64                     `json:"group_id"`
	GroupName     string                    `json:"group_name"`
	Status        string                    `json:"status"`
	StartsAt      *time.Time                `json:"starts_at,omitempty"`
	ExpiresAt     *time.Time                `json:"expires_at,omitempty"`
	ExpiresInDays int                       `json:"expires_in_days"`
	Daily         *UpMonAdminSubUsageWindow `json:"daily,omitempty"`
	Weekly        *UpMonAdminSubUsageWindow `json:"weekly,omitempty"`
	Monthly       *UpMonAdminSubUsageWindow `json:"monthly,omitempty"`
}

// UpMonAdminSubUsageWindow is one subscription usage window.
type UpMonAdminSubUsageWindow struct {
	LimitUSD         float64    `json:"limit_usd"`
	UsedUSD          float64    `json:"used_usd"`
	RemainingUSD     float64    `json:"remaining_usd"`
	RemainingPercent float64    `json:"remaining_percent"`
	UsedPercent      float64    `json:"used_percent"`
	WindowStart      *time.Time `json:"window_start,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	ResetsInSeconds  int64      `json:"resets_in_seconds"`
}

// UpMonAdminSubscriptionUsageInfo is the subscription usage payload.
type UpMonAdminSubscriptionUsageInfo struct {
	Items []UpMonAdminSubscriptionUsage `json:"items"`
}

// UpMonAdminOpsRepository is the storage surface the operations facade needs.
type UpMonAdminOpsRepository interface {
	// WithChannelTransaction binds channel CRUD and credential writes to one transaction.
	WithChannelTransaction(ctx context.Context, write func(UpMonAdminRepository, UpMonAdminOpsRepository) error) error
	CredentialStatus(ctx context.Context, channelID int64) (*UpMonAdminCredentialStatus, error)
	// StoreCredential encrypts the plaintext with the host encryptor and writes
	// it as state=wrapped. The plaintext never reaches storage.
	StoreCredential(ctx context.Context, channelID int64, mode, plaintext string) (*UpMonAdminCredentialStatus, error)
	ChannelLoginSecret(ctx context.Context, channelID int64) (*UpMonAdminLoginSecret, error)
	ClearLoginInfo(ctx context.Context, channelID int64) (*UpMonAdminClearLoginResult, error)
	// RecordAnnouncements upserts announcements into upmon_events with the
	// import-compatible dedup key; it returns how many were newly inserted.
	RecordAnnouncements(ctx context.Context, channelID int64, items []UpMonAnnouncement) (int, error)
	ListAnnouncementEvents(ctx context.Context, channelID int64, page, pageSize int) ([]UpMonAdminAnnouncement, int, error)
	ListRateChangeEvents(ctx context.Context, channelID int64, page, pageSize int, groupOnly bool) ([]UpMonAdminRateChange, int, error)
	ListGlobalAnnouncementEvents(ctx context.Context, page, pageSize int) ([]UpMonAdminAnnouncement, int, error)
	ListGlobalRateChangeEvents(ctx context.Context, page, pageSize int) ([]UpMonAdminRateChange, int, error)
}

func upMonPageNorm(page, pageSize int) (int, int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize, page
}

func upMonPages(total, pageSize int) int {
	if pageSize <= 0 {
		return 1
	}
	pages := (total + pageSize - 1) / pageSize
	if pages < 1 {
		pages = 1
	}
	return pages
}

func (s *UpMonAdminService) opsRepo() (UpMonAdminOpsRepository, error) {
	if s == nil || s.Ops == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor ops repository is not configured")
	}
	return s.Ops, nil
}

func (s *UpMonAdminService) opsConnector(t UpMonChannelType) (UpMonConnector, error) {
	if s != nil && s.ConnectorFor != nil {
		return s.ConnectorFor(t)
	}
	return UpMonConnectorFor(t)
}

// ChannelCredential GET /channels/:id/credential — metadata only, never the
// ciphertext and never the plaintext.
func (s *UpMonAdminService) ChannelCredential(ctx context.Context, channelID int64) (*UpMonAdminCredentialStatus, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	return repo.CredentialStatus(ctx, channelID)
}

// The editor has one Save action. A failed credential write must leave no channel edit behind.
func (s *UpMonAdminService) saveChannel(ctx context.Context, credential UpMonAdminCredentialInput, write func(UpMonAdminRepository) (*UpMonAdminChannel, error)) (*UpMonAdminChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor is not configured")
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, err
	}
	var saved *UpMonAdminChannel
	if credential.Credential == nil || strings.TrimSpace(*credential.Credential) == "" {
		saved, err = write(s.Repo)
	} else {
		ops, opsErr := s.opsRepo()
		if opsErr != nil {
			return nil, opsErr
		}
		err = ops.WithChannelTransaction(ctx, func(repo UpMonAdminRepository, txOps UpMonAdminOpsRepository) error {
			ch, err := write(repo)
			if err != nil {
				return err
			}
			txService := UpMonAdminService{Repo: repo, Ops: txOps}
			if _, err := txService.UpdateChannelCredential(ctx, ch.ID, credential); err != nil {
				return err
			}
			saved, err = repo.GetChannel(ctx, ch.ID)
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	saved.refreshDetails(s.now(), defaultInterval)
	return saved, nil
}

func (s *UpMonAdminService) CreateChannelWithCredential(ctx context.Context, credential UpMonAdminCredentialInput, in UpMonAdminChannelInput) (*UpMonAdminChannel, error) {
	if credential.CredentialMode != nil {
		in.CredentialMode = strings.TrimSpace(*credential.CredentialMode)
	}
	if in.CredentialMode != "" && in.CredentialMode != "token" && in.CredentialMode != "password" {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "credential_mode must be password or token")
	}
	return s.saveChannel(ctx, credential, func(repo UpMonAdminRepository) (*UpMonAdminChannel, error) {
		return (&UpMonAdminService{Repo: repo}).CreateChannel(ctx, in)
	})
}

func (s *UpMonAdminService) UpdateChannelWithCredential(ctx context.Context, id, revision int64, credential UpMonAdminCredentialInput, patch UpMonAdminChannelPatch) (*UpMonAdminChannel, error) {
	return s.saveChannel(ctx, credential, func(repo UpMonAdminRepository) (*UpMonAdminChannel, error) {
		return (&UpMonAdminService{Repo: repo}).UpdateChannel(ctx, id, revision, patch)
	})
}

// UpdateChannelCredential PUT /channels/:id/credential.
//
// Contract: omitting the secret (or sending an empty/blank value) keeps the
// stored credential untouched and answers preserved=true; only a non-blank
// value replaces it, encrypted by the host SecretEncryptor.
func (s *UpMonAdminService) UpdateChannelCredential(ctx context.Context, channelID int64, in UpMonAdminCredentialInput) (*UpMonAdminCredentialStatus, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	blank := in.Credential == nil || strings.TrimSpace(*in.Credential) == ""
	if blank {
		status, err := repo.CredentialStatus(ctx, channelID)
		if err != nil {
			return nil, err
		}
		status.Preserved = true
		return status, nil
	}
	mode := "password"
	if in.CredentialMode != nil && strings.TrimSpace(*in.CredentialMode) != "" {
		mode = strings.TrimSpace(*in.CredentialMode)
	}
	if mode != "password" && mode != "token" {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "credential_mode must be password or token")
	}
	return repo.StoreCredential(ctx, channelID, mode, *in.Credential)
}

// TestChannelLogin POST /channels/:id/test-login — a live login through the
// same connector refresh uses. The session is not persisted.
func (s *UpMonAdminService) TestChannelLogin(ctx context.Context, channelID int64) (*UpMonAdminTestLoginResult, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	secret, err := repo.ChannelLoginSecret(ctx, channelID)
	if err != nil {
		return nil, err
	}
	out := &UpMonAdminTestLoginResult{
		ChannelID:       channelID,
		CredentialMode:  secret.CredentialMode,
		CredentialState: secret.State,
		SessionStored:   false,
	}
	if !secret.HasCredential || strings.TrimSpace(secret.Password) == "" {
		out.OK = false
		out.Kind = UpMonErrLoginFailed
		out.Message = "channel credential is not usable (state=" + secret.State + ")"
		return out, nil
	}
	conn, err := s.opsConnector(secret.Type)
	if err != nil {
		return nil, err
	}
	cfg := secret.config()
	started := time.Now()
	session, loginErr := conn.Login(ctx, cfg)
	out.ElapsedMS = time.Since(started).Milliseconds()
	if loginErr != nil {
		out.OK = false
		out.Kind = UpMonErrorKindOf(loginErr)
		if out.Kind == "" {
			out.Kind = UpMonErrLoginFailed
		}
		out.Message = upMonPublicError(loginErr)
		return out, nil
	}
	if session == nil || (strings.TrimSpace(session.AccessToken) == "" && strings.TrimSpace(session.Cookie) == "") {
		out.OK = false
		out.Kind = UpMonErrLoginFailed
		out.Message = "login returned an empty session"
		return out, nil
	}
	out.OK = true
	out.Message = "login ok"
	return out, nil
}

// ClearChannelLoginInfo POST /channels/:id/clear-login-info.
//
// The monitor persists no login sessions, so clearing login info clears the
// recorded last_error and, for token-mode channels, drops the stored token
// (state=missing). A password-mode credential is kept — the reference service
// clears only the error for password logins too.
func (s *UpMonAdminService) ClearChannelLoginInfo(ctx context.Context, channelID int64) (*UpMonAdminClearLoginResult, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	return repo.ClearLoginInfo(ctx, channelID)
}

// fetchAnnouncements logs in and reads upstream announcements live.
func (s *UpMonAdminService) fetchAnnouncements(ctx context.Context, channelID int64) ([]UpMonAnnouncement, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	secret, err := repo.ChannelLoginSecret(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !secret.HasCredential || strings.TrimSpace(secret.Password) == "" {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "channel credential is not usable (state="+secret.State+")")
	}
	conn, err := s.opsConnector(secret.Type)
	if err != nil {
		return nil, err
	}
	cfg := secret.config()
	session, err := conn.Login(ctx, cfg)
	if err != nil {
		return nil, upMonOpsConnectorError(err)
	}
	items, err := conn.GetAnnouncements(ctx, cfg, session)
	if err != nil {
		return nil, upMonOpsConnectorError(err)
	}
	return items, nil
}

// Expose classification without echoing a provider response containing credentials.
func upMonOpsConnectorError(err error) error {
	if err == nil {
		return nil
	}
	kind := UpMonErrorKindOf(err)
	if kind == "" {
		kind = UpMonErrUnknown
	}
	return UpMonAdminError(UpMonAdminErrUnavailable, "upstream "+string(kind))
}

// ChannelAnnouncements GET /channels/:id/announcements?page=&page_size=&live=0|1
//
// live=1 (the default) reads the upstream now, persists every announcement into
// upmon_events with the import-compatible dedup key, then returns the stored
// page. live=0 only reads what is already stored.
func (s *UpMonAdminService) ChannelAnnouncements(ctx context.Context, channelID int64, page, pageSize int, live bool) (*UpMonAdminAnnouncementPage, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	page, pageSize, _ = upMonPageNorm(page, pageSize)
	result := &UpMonAdminAnnouncementPage{Page: page, PageSize: pageSize}
	if live {
		items, err := s.fetchAnnouncements(ctx, channelID)
		if err != nil {
			// An upstream that does not expose announcements answers unavailable
			// with a reason instead of inventing rows.
			result.UpstreamState = "unavailable"
			result.UpstreamReason = err.Error()
		} else {
			if _, err := repo.RecordAnnouncements(ctx, channelID, items); err != nil {
				return nil, err
			}
			result.UpstreamState = "ok"
		}
	}
	rows, total, err := repo.ListAnnouncementEvents(ctx, channelID, page, pageSize)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []UpMonAdminAnnouncement{}
	}
	result.Items = rows
	result.Total = total
	result.Pages = upMonPages(total, pageSize)
	return result, nil
}

// GlobalAnnouncements lists locally stored announcements across monitored channels.
func (s *UpMonAdminService) GlobalAnnouncements(ctx context.Context, page, pageSize int) (*UpMonAdminAnnouncementPage, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	page, pageSize, _ = upMonPageNorm(page, pageSize)
	rows, total, err := repo.ListGlobalAnnouncementEvents(ctx, page, pageSize)
	if err != nil {
		return nil, err
	}
	return &UpMonAdminAnnouncementPage{
		Items: rows, Total: total, Page: page, PageSize: pageSize, Pages: upMonPages(total, pageSize),
	}, nil
}

// GlobalRateChanges lists locally stored group ratio changes across monitored channels.
func (s *UpMonAdminService) GlobalRateChanges(ctx context.Context, page, pageSize int) (*UpMonAdminRateChangePage, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	page, pageSize, _ = upMonPageNorm(page, pageSize)
	rows, total, err := repo.ListGlobalRateChangeEvents(ctx, page, pageSize)
	if err != nil {
		return nil, err
	}
	return &UpMonAdminRateChangePage{
		Items: rows, Total: total, Page: page, PageSize: pageSize, Pages: upMonPages(total, pageSize),
	}, nil
}

// ChannelRateChanges includes recorded completion-only changes unless groupOnly is set.
func (s *UpMonAdminService) ChannelRateChanges(ctx context.Context, channelID int64, page, pageSize int, groupOnly bool) (*UpMonAdminRateChangePage, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	page, pageSize, _ = upMonPageNorm(page, pageSize)
	rows, total, err := repo.ListRateChangeEvents(ctx, channelID, page, pageSize, groupOnly)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []UpMonAdminRateChange{}
	}
	return &UpMonAdminRateChangePage{
		Items: rows, Total: total, Page: page, PageSize: pageSize, Pages: upMonPages(total, pageSize),
	}, nil
}

// ChannelSubscriptionUsage GET /channels/:id/subscription-usage
func (s *UpMonAdminService) ChannelSubscriptionUsage(ctx context.Context, channelID int64) (*UpMonAdminSubscriptionUsageInfo, error) {
	repo, err := s.opsRepo()
	if err != nil {
		return nil, err
	}
	secret, err := repo.ChannelLoginSecret(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if secret.Type == UpMonTypeNewAPI {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "newapi has no subscription usage endpoint")
	}
	if !secret.HasCredential || strings.TrimSpace(secret.Password) == "" {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "channel credential is not usable (state="+secret.State+")")
	}
	conn, err := s.opsConnector(secret.Type)
	if err != nil {
		return nil, err
	}
	cfg := secret.config()
	session, err := conn.Login(ctx, cfg)
	if err != nil {
		return nil, upMonOpsConnectorError(err)
	}
	items, err := conn.GetSubscriptionUsage(ctx, cfg, session)
	if err != nil {
		return nil, upMonOpsConnectorError(err)
	}
	out := &UpMonAdminSubscriptionUsageInfo{Items: make([]UpMonAdminSubscriptionUsage, 0, len(items))}
	for _, it := range items {
		row := UpMonAdminSubscriptionUsage{
			ID: it.ID, GroupID: it.GroupID, GroupName: it.GroupName, Status: it.Status,
			StartsAt: it.StartsAt, ExpiresAt: it.ExpiresAt, ExpiresInDays: it.ExpiresInDays,
			Daily: upMonSubWindow(it.Daily), Weekly: upMonSubWindow(it.Weekly), Monthly: upMonSubWindow(it.Monthly),
		}
		out.Items = append(out.Items, row)
	}
	return out, nil
}

func upMonSubWindow(w *UpMonSubscriptionWindow) *UpMonAdminSubUsageWindow {
	if w == nil {
		return nil
	}
	remainingPct := 0.0
	if w.LimitUSD > 0 {
		remainingPct = w.RemainingUSD / w.LimitUSD * 100
	}
	return &UpMonAdminSubUsageWindow{
		LimitUSD: w.LimitUSD, UsedUSD: w.UsedUSD, RemainingUSD: w.RemainingUSD,
		RemainingPercent: remainingPct, UsedPercent: w.Percentage,
		WindowStart: w.WindowStart, ResetsAt: w.ResetsAt, ResetsInSeconds: w.ResetsInSeconds,
	}
}
