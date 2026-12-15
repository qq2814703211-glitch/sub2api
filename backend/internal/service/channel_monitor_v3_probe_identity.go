package service

import "context"

const ChannelMonitorV3ProbeSignupSource = "channel_monitor_v3"
const ChannelMonitorV3ProbeEmailSuffix = "@channel-monitor-v3.invalid"

// ChannelMonitorV3ProbeCredential stays inside the gateway process. The
// group binding is checked again when the request enters the gateway.
type ChannelMonitorV3ProbeCredential struct {
	UserID   int64
	GroupID  int64
	KeyID    int64
	Key      string
	Platform string
}

// IsChannelMonitorV3SystemAccount identifies accounts reserved for gateway keys.
// On the gateway, a reserved account must also pass the live key binding check.
func (u *User) IsChannelMonitorV3SystemAccount() bool {
	return u != nil && u.SignupSource == ChannelMonitorV3ProbeSignupSource
}

type channelMonitorV3KeyBinding struct {
	userID, keyID, groupID int64
}

// IsChannelMonitorV3Probe is true only for a gateway key checked against the
// current database binding and used with that binding's original group.
func (key *APIKey) IsChannelMonitorV3Probe() bool {
	if key == nil || key.monitorV3Binding == nil || key.User == nil || key.GroupID == nil || key.Group == nil {
		return false
	}
	binding := key.monitorV3Binding
	return key.ID == binding.keyID && key.UserID == binding.userID && key.User.ID == binding.userID &&
		*key.GroupID == binding.groupID && key.Group.ID == binding.groupID
}

type channelMonitorV3KeyVerifier interface {
	VerifyChannelMonitorV3Key(ctx context.Context, userID, keyID, groupID int64, key, platform string) (bool, error)
}

func (s *APIKeyService) verifyChannelMonitorV3Key(ctx context.Context, key *APIKey, credential string) (*APIKey, error) {
	if key == nil || !key.User.IsChannelMonitorV3SystemAccount() {
		return key, nil
	}
	verifier, ok := s.apiKeyRepo.(channelMonitorV3KeyVerifier)
	if !ok || key.User.ID != key.UserID || key.GroupID == nil || key.Group == nil || key.Group.ID != *key.GroupID {
		return nil, ErrAPIKeyNotFound
	}
	valid, err := verifier.VerifyChannelMonitorV3Key(ctx, key.UserID, key.ID, *key.GroupID, credential, key.Group.Platform)
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, ErrAPIKeyNotFound
	}
	group := *key.Group
	// A fallback would measure a different group from the one recorded in the sample.
	group.FallbackGroupID = nil
	group.FallbackGroupIDOnInvalidRequest = nil
	verified := *key
	verified.Group = &group
	verified.monitorV3Binding = &channelMonitorV3KeyBinding{userID: key.UserID, keyID: key.ID, groupID: *key.GroupID}
	return &verified, nil
}
