//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackgroundJobsEnabledDefaultsOnAndHonorsExplicitOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset", value: "", want: true},
		{name: "enabled", value: "true", want: true},
		{name: "disabled", value: "false", want: false},
		{name: "case and whitespace", value: " FALSE ", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BACKGROUND_JOBS_ENABLED", tc.value)
			require.Equal(t, tc.want, BackgroundJobsEnabled())
		})
	}
}

func TestEmailQueueWorkersFollowBackgroundJobsGate(t *testing.T) {
	t.Setenv("REQUEST_CONSUMERS_ENABLED", "")
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	q := NewEmailQueueService(nil, 1)
	require.NotNil(t, q)
	require.Empty(t, q.taskChan)
}

func TestRequestConsumersGate(t *testing.T) {
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	t.Setenv("REQUEST_CONSUMERS_ENABLED", "")
	require.False(t, RequestConsumersEnabled())
	t.Setenv("REQUEST_CONSUMERS_ENABLED", " TRUE ")
	require.True(t, RequestConsumersEnabled())
	require.False(t, BackgroundJobsEnabled())
	t.Setenv("BACKGROUND_JOBS_ENABLED", "true")
	t.Setenv("REQUEST_CONSUMERS_ENABLED", "false")
	require.True(t, RequestConsumersEnabled())
}

func TestRequestConsumersEmailQueueConsumesLocalWork(t *testing.T) {
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	t.Setenv("REQUEST_CONSUMERS_ENABLED", "true")
	q := NewEmailQueueService(nil, 1)
	t.Cleanup(q.Stop)
	// The unknown task is handled locally without contacting an SMTP server.
	q.taskChan <- EmailTask{TaskType: "consumer-probe"}
	require.Eventually(t, func() bool { return len(q.taskChan) == 0 }, time.Second, time.Millisecond)
}

type localAuditRepository struct {
	AuditLogRepository
	writes chan *AuditLog
}

func (r *localAuditRepository) BatchInsert(_ context.Context, logs []*AuditLog) (int64, error) {
	for _, entry := range logs {
		r.writes <- entry
	}
	return int64(len(logs)), nil
}

func TestRequestConsumersAuditLogFlushesLocalWorkOnShutdown(t *testing.T) {
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	t.Setenv("REQUEST_CONSUMERS_ENABLED", "true")
	repo := &localAuditRepository{writes: make(chan *AuditLog, 1)}
	audit := ProvideAuditLogService(repo, nil)
	audit.Record(&AuditLog{Action: "consumer-probe"})
	audit.Stop()
	require.Len(t, repo.writes, 1)
	require.Equal(t, "consumer-probe", (<-repo.writes).Action)
}
