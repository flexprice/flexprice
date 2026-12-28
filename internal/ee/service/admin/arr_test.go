package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	arractivities "github.com/flexprice/flexprice/internal/temporal/activities/arr"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

type fakeARRService struct {
	real    service.ARRService
	calls   []string
	forces  []bool
	skipEnv map[string]bool
	errEnv  map[string]error
}

func (f *fakeARRService) ComputeSubscription(_ context.Context, _ string) error { return nil }
func (f *fakeARRService) CalcVersion(_ context.Context) (int, error)            { return 1, nil }
func (f *fakeARRService) StartReplay(_ context.Context, _ time.Time) (string, bool, error) {
	return "", false, nil
}
func (f *fakeARRService) StartProductCompute(ctx context.Context, productID, runID string) error {
	return f.real.StartProductCompute(ctx, productID, runID)
}

func (f *fakeARRService) ListEnabledEnvironments(ctx context.Context) ([]types.TenantEnvironment, error) {
	return f.real.ListEnabledEnvironments(ctx)
}
func (f *fakeARRService) ResolveEventTarget(_ context.Context, _ types.WebhookEventName, _ json.RawMessage) (string, types.ARRComputeScope, string, error) {
	return "", "", "", nil
}
func (f *fakeARRService) RegisterHandler(_ *pubsubRouter.Router, _ *config.Configuration) {
}
func (f *fakeARRService) GetARRWaterfall(_ context.Context, _ *dto.ArrWaterfallRequest) (*dto.ArrWaterfallResponse, error) {
	return nil, nil
}
func (f *fakeARRService) StartBackfill(ctx context.Context, force bool) (string, bool, error) {
	envID := types.GetEnvironmentID(ctx)
	f.calls = append(f.calls, envID)
	f.forces = append(f.forces, force)
	wfID := "arr-backfill-" + envID + "-v1"
	if err, ok := f.errEnv[envID]; ok {
		return wfID, false, err
	}
	if f.skipEnv[envID] {
		return wfID, false, nil
	}
	return wfID, true, nil
}

func newARRAdminTestService(t *testing.T) (*arrService, *fakeARRService, *settingsTestDeps) {
	t.Helper()
	d := newSettingsTestDeps(t)
	ten, err := d.tenants.GetByID(context.Background(), settingsTenantID)
	require.NoError(t, err)
	ten.Status = types.StatusPublished
	require.NoError(t, d.tenants.Update(context.Background(), ten))
	d.withEnvironment(t, settingsTenantID, "env_1")
	d.withEnvironment(t, settingsTenantID, "env_2")

	fakeARR := &fakeARRService{real: service.NewARRService(d.params), skipEnv: map[string]bool{}, errEnv: map[string]error{}}
	svc := &arrService{
		ServiceParams: d.params,
		arr:           fakeARR,
	}
	return svc, fakeARR, d
}

func seedARRSetting(t *testing.T, d *settingsTestDeps, tenantID, envID string, enabled bool) {
	t.Helper()
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	require.NoError(t, d.params.SettingsRepo.Create(ctx, &settings.Setting{
		ID:            "set_" + envID,
		Key:           types.SettingKeyARRConfig,
		Value:         map[string]interface{}{"enabled": enabled},
		EnvironmentID: envID,
		BaseModel:     types.BaseModel{TenantID: tenantID, Status: types.StatusPublished},
	}))
}

func TestAdminARRStartBackfill_SingleEnvAndValidation(t *testing.T) {
	t.Run("validation rejects partial target and force on all-envs", func(t *testing.T) {
		svc, _, _ := newARRAdminTestService(t)
		_, err := svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{TenantID: settingsTenantID})
		require.True(t, ierr.IsValidation(err))

		_, err = svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{Force: true})
		require.True(t, ierr.IsValidation(err))
	})

	t.Run("single env forwards force and returns conflict on running", func(t *testing.T) {
		svc, fakeARR, _ := newARRAdminTestService(t)
		resp, err := svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{
			TenantID:      settingsTenantID,
			EnvironmentID: "env_1",
			Force:         true,
		})
		require.NoError(t, err)
		require.Equal(t, 1, resp.Started)
		require.Equal(t, []string{"env_1"}, fakeARR.calls)
		require.Equal(t, []bool{true}, fakeARR.forces)

		fakeARR.errEnv["env_1"] = ierr.NewError("running").Mark(ierr.ErrAlreadyExists)
		_, err = svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{
			TenantID:      settingsTenantID,
			EnvironmentID: "env_1",
			Force:         true,
		})
		require.True(t, ierr.IsAlreadyExists(err))
	})
}

func TestAdminARRStartBackfill_AllEnvironments(t *testing.T) {
	t.Run("starts the all-environments workflow", func(t *testing.T) {
		svc, fakeARR, _ := newARRAdminTestService(t)
		runs := &fakeBackfillRuns{}
		svc.runs = runs

		resp, err := svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{})
		require.NoError(t, err)
		require.Equal(t, &admindto.StartARRBackfillResponse{WorkflowID: "arr-backfill-all"}, resp)
		require.Equal(t, "arr-backfill-all", runs.startedID)
		require.Equal(t, types.TemporalARRBackfillWorkflow, runs.startedWorkflow)
		require.Empty(t, fakeARR.calls)
	})

	t.Run("running workflow is a no-op", func(t *testing.T) {
		svc, _, _ := newARRAdminTestService(t)
		svc.runs = &fakeBackfillRuns{startErr: serviceerror.NewWorkflowExecutionAlreadyStarted("running", "", "")}

		resp, err := svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{})
		require.NoError(t, err)
		require.Equal(t, &admindto.StartARRBackfillResponse{WorkflowID: "arr-backfill-all"}, resp)
	})

	t.Run("start failure is returned", func(t *testing.T) {
		svc, _, _ := newARRAdminTestService(t)
		svc.runs = &fakeBackfillRuns{startErr: fmt.Errorf("temporal down")}

		_, err := svc.StartBackfill(context.Background(), admindto.StartARRBackfillRequest{})
		require.Error(t, err)
		require.True(t, ierr.IsInternal(err))
	})
}

func TestStartARRBackfills_EnabledEnvironments(t *testing.T) {
	t.Run("global off picks only per-env enabled", func(t *testing.T) {
		_, fakeARR, d := newARRAdminTestService(t)
		seedARRSetting(t, d, settingsTenantID, "env_1", true)
		seedARRSetting(t, d, settingsTenantID, "env_2", false)

		require.NoError(t, arractivities.NewARRActivities(nil, nil, fakeARR, logger.NewNoopLogger()).StartARRBackfills(context.Background()))
		require.Equal(t, []string{"env_1"}, fakeARR.calls)
		require.Equal(t, []bool{false}, fakeARR.forces)
	})

	t.Run("global on discovers all environments and respects explicit disable", func(t *testing.T) {
		_, fakeARR, d := newARRAdminTestService(t)
		d.params.Config.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagARR: {Enabled: true}}
		seedARRSetting(t, d, settingsTenantID, "env_2", false)

		require.NoError(t, arractivities.NewARRActivities(nil, nil, fakeARR, logger.NewNoopLogger()).StartARRBackfills(context.Background()))
		require.Equal(t, []string{"env_1"}, fakeARR.calls)
	})

	t.Run("one environment failing does not stop the others", func(t *testing.T) {
		_, fakeARR, d := newARRAdminTestService(t)
		seedARRSetting(t, d, settingsTenantID, "env_1", true)
		seedARRSetting(t, d, settingsTenantID, "env_2", true)
		fakeARR.errEnv["env_1"] = fmt.Errorf("boom")

		require.ErrorContains(t, arractivities.NewARRActivities(nil, nil, fakeARR, logger.NewNoopLogger()).StartARRBackfills(context.Background()), "boom")
		require.ElementsMatch(t, []string{"env_1", "env_2"}, fakeARR.calls)
	})
}

func TestAdminARRGetWorkflowStatus(t *testing.T) {
	svc, _, _ := newARRAdminTestService(t)
	runs := &fakeBackfillRuns{}
	svc.runs = runs

	_, err := svc.GetWorkflowStatus(context.Background(), "missing", "")
	require.True(t, ierr.IsNotFound(err))

	runs.state = &replayRunState{runID: "run-1", status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING, activityStarted: true, attempt: 2, lastFailure: "db down"}
	run, err := svc.GetWorkflowStatus(context.Background(), "revenue-recognition-backfill-env_1", "")
	require.NoError(t, err)
	require.Equal(t, admindto.ReplayStatusRunning, run.Status)
	require.Equal(t, int32(2), run.Attempt)
	require.Equal(t, "db down", run.LastError)
}
