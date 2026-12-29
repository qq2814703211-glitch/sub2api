package service

import (
	"context"
	"math"
)

const (
	// UpMonDefaultRefreshIntervalSeconds is the fallback for sites without a saved setting.
	UpMonDefaultRefreshIntervalSeconds = 300
	UpMonMaxRefreshIntervalSeconds     = math.MaxInt32
)

func validUpMonRefreshInterval(seconds int) bool {
	return seconds >= 1 && seconds <= UpMonMaxRefreshIntervalSeconds
}

type upMonRefreshIntervalRepository interface {
	DefaultRefreshInterval(ctx context.Context) (int, error)
	SetDefaultRefreshInterval(ctx context.Context, seconds int) error
}

func (s *UpMonAdminService) defaultRefreshInterval(ctx context.Context) (int, error) {
	if repo, ok := s.Repo.(upMonRefreshIntervalRepository); ok {
		return repo.DefaultRefreshInterval(ctx)
	}
	return UpMonDefaultRefreshIntervalSeconds, nil
}

// SetDefaultRefreshInterval changes the default for channels that inherit it.
func (s *UpMonAdminService) SetDefaultRefreshInterval(ctx context.Context, seconds int) error {
	if !validUpMonRefreshInterval(seconds) {
		return UpMonAdminError(UpMonAdminErrInvalid, "invalid refresh interval")
	}
	if s != nil {
		if repo, ok := s.Repo.(upMonRefreshIntervalRepository); ok {
			return repo.SetDefaultRefreshInterval(ctx, seconds)
		}
	}
	return UpMonAdminError(UpMonAdminErrUnavailable, "refresh interval settings are unavailable")
}
