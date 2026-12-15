package service

import "strings"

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

func (u *User) IsChannelMonitorV3ProbeUser() bool {
	return u != nil && strings.HasSuffix(strings.ToLower(u.Email), ChannelMonitorV3ProbeEmailSuffix)
}
