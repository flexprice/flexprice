package cron

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type stubARRReplayService struct {
	service.ARRService
	envs    []types.TenantEnvironment
	errByID map[string]error
	called  []types.TenantEnvironment
}

func (s *stubARRReplayService) ListEnabledEnvironments(_ context.Context) ([]types.TenantEnvironment, error) {
	return s.envs, nil
}

func (s *stubARRReplayService) StartReplay(ctx context.Context, _ time.Time) (string, bool, error) {
	te := types.TenantEnvironment{TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx)}
	s.called = append(s.called, te)
	if err, ok := s.errByID[te.EnvironmentID]; ok {
		return "", false, err
	}
	return "arr-replay-" + te.EnvironmentID, true, nil
}

func TestTriggerARRReplayActivity_IsolatesPerEnvErrors(t *testing.T) {
	envs := []types.TenantEnvironment{
		{TenantID: "t1", EnvironmentID: "e1"},
		{TenantID: "t1", EnvironmentID: "e2"},
		{TenantID: "t2", EnvironmentID: "e3"},
	}
	svc := &stubARRReplayService{envs: envs, errByID: map[string]error{"e2": errors.New("boom")}}
	acts := NewARRReplayActivities(svc, logger.NewNoopLogger())

	require.ErrorContains(t, acts.TriggerARRReplayActivity(context.Background(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)), "boom")
	require.Equal(t, envs, svc.called)
}
