package workflows

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	arractivities "github.com/flexprice/flexprice/internal/temporal/activities/arr"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func listARRSubscriptionsStub(_ context.Context, _ models.ListARRSubscriptionsInput) (*models.ListARRSubscriptionsResult, error) {
	return nil, nil
}

func computeARRBatchStub(_ context.Context, _ models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
	return nil, nil
}

func resolveARRReplayTargetsStub(_ context.Context, _ models.ResolveARRReplayTargetsInput) (*models.ResolveARRReplayTargetsResult, error) {
	return nil, nil
}

func newARRTestEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(listARRSubscriptionsStub, activity.RegisterOptions{Name: ActivityListARRSubscriptions})
	env.RegisterActivityWithOptions(computeARRBatchStub, activity.RegisterOptions{Name: ActivityComputeARRBatch})
	env.RegisterActivityWithOptions(resolveARRReplayTargetsStub, activity.RegisterOptions{Name: ActivityResolveARRReplayTargets})
	return env
}

func TestARRCompute_PagingBatchingAndPartialFailures(t *testing.T) {
	env := newARRTestEnv()

	page1IDs := make([]string, 600)
	for i := range page1IDs {
		page1IDs[i] = fmt.Sprintf("sub_%04d", i+1)
	}
	page2IDs := make([]string, 50)
	for i := range page2IDs {
		page2IDs[i] = fmt.Sprintf("sub_%04d", 601+i)
	}

	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, models.ListARRSubscriptionsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		Scope:         types.ARRComputeScopeEnvironment,
		Cursor:        "",
		Limit:         arrPageSize,
	}).Return(&models.ListARRSubscriptionsResult{
		SubscriptionIDs: page1IDs,
		NextCursor:      "sub_0600",
		HasMore:         true,
	}, nil).Once()

	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, models.ListARRSubscriptionsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		Scope:         types.ARRComputeScopeEnvironment,
		Cursor:        "sub_0600",
		Limit:         arrPageSize,
	}).Return(&models.ListARRSubscriptionsResult{
		SubscriptionIDs: page2IDs,
		NextCursor:      "sub_0650",
		HasMore:         false,
	}, nil).Once()

	var (
		mu         sync.Mutex
		batchSizes []int
	)
	env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
			mu.Lock()
			batchSizes = append(batchSizes, len(in.SubscriptionIDs))
			mu.Unlock()
			var failed []string
			if len(in.SubscriptionIDs) > 0 && in.SubscriptionIDs[0] == "sub_0101" {
				failed = []string{"sub_0101"}
			}
			return &models.ComputeARRBatchResult{
				ProcessedCount: len(in.SubscriptionIDs),
				FailedIDs:      failed,
			}, nil
		},
	)

	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:       "t1",
		EnvironmentID:  "e1",
		Scope:          types.ARRComputeScopeEnvironment,
		ARRCalcVersion: 1,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "ARR environment failed for one or more subscriptions")
	// 600 IDs -> 6 batches of 100 (wave of 5 + wave of 1); 50 IDs -> 1 batch of 50.
	require.Equal(t, []int{100, 100, 100, 100, 100, 100, 50}, batchSizes)
	env.AssertExpectations(t)
}

func TestARRCompute_ContinueAsNewAfter50Pages(t *testing.T) {
	env := newARRTestEnv()

	pageNum := 0
	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ models.ListARRSubscriptionsInput) (*models.ListARRSubscriptionsResult, error) {
			pageNum++
			id := fmt.Sprintf("sub_%04d", pageNum)
			return &models.ListARRSubscriptionsResult{
				SubscriptionIDs: []string{id},
				NextCursor:      id,
				HasMore:         true,
			}, nil
		},
	)

	env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
			var failed []string
			if in.SubscriptionIDs[0] == "sub_0025" {
				failed = []string{"sub_0025"}
			}
			return &models.ComputeARRBatchResult{
				ProcessedCount: len(in.SubscriptionIDs),
				FailedIDs:      failed,
			}, nil
		},
	)

	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:       "t1",
		EnvironmentID:  "e1",
		Scope:          types.ARRComputeScopeEnvironment,
		ARRCalcVersion: 2,
		ProcessedCount: 10,
		FailedIDs:      []string{"sub_prev"},
	})

	require.True(t, env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	require.True(t, workflow.IsContinueAsNewError(err), "expected ContinueAsNewError, got %v", err)
	require.Equal(t, arrPagesPerRun, pageNum)

	var canErr *workflow.ContinueAsNewError
	require.ErrorAs(t, err, &canErr)
	require.Equal(t, "ARRCompute", canErr.WorkflowType.Name)

	var nextIn models.ARRComputeInput
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(canErr.Input, &nextIn))
	require.Equal(t, "sub_0050", nextIn.Cursor)
	require.Equal(t, 60, nextIn.ProcessedCount)
	require.Equal(t, []string{"sub_prev", "sub_0025"}, nextIn.FailedIDs)
	require.Equal(t, 2, nextIn.ARRCalcVersion)
}

func TestARRCompute_ValidationError(t *testing.T) {
	env := newARRTestEnv()
	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		Scope:         types.ARRComputeScopeCustomer,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertNotCalled(t, ActivityListARRSubscriptions, mock.Anything, mock.Anything)
}

func TestARRCompute_ReplayDirectAndBulkTargets(t *testing.T) {
	env := newARRTestEnv()
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	env.OnActivity(ActivityResolveARRReplayTargets, mock.Anything, models.ResolveARRReplayTargetsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		WindowStart:   start,
		WindowEnd:     end,
		AfterID:       "",
		Limit:         arrPageSize,
	}).Return(&models.ResolveARRReplayTargetsResult{
		SubscriptionIDs: []string{"sub_1", "sub_2"},
		BulkTargets:     []models.ARRReplayBulkTarget{{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"}},
		NextCursor:      "ev_10",
		HasMore:         true,
	}, nil).Once()

	env.OnActivity(ActivityResolveARRReplayTargets, mock.Anything, models.ResolveARRReplayTargetsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		WindowStart:   start,
		WindowEnd:     end,
		AfterID:       "ev_10",
		Limit:         arrPageSize,
	}).Return(&models.ResolveARRReplayTargetsResult{
		SubscriptionIDs: []string{"sub_2", "sub_3"},
		BulkTargets: []models.ARRReplayBulkTarget{
			{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"},
			{Scope: types.ARRComputeScopeAddon, ScopeID: "addon_1"},
		},
		NextCursor: "ev_20",
		HasMore:    false,
	}, nil).Once()

	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, models.ListARRSubscriptionsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		Scope:         types.ARRComputeScopePlan,
		ScopeID:       "plan_1",
		Limit:         arrPageSize,
	}).Return(&models.ListARRSubscriptionsResult{
		SubscriptionIDs: []string{"sub_10", "sub_11"},
		HasMore:         false,
	}, nil).Once()

	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, models.ListARRSubscriptionsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		Scope:         types.ARRComputeScopeAddon,
		ScopeID:       "addon_1",
		Limit:         arrPageSize,
	}).Return(&models.ListARRSubscriptionsResult{
		SubscriptionIDs: []string{"sub_20"},
		HasMore:         false,
	}, nil).Once()

	var computed [][]string
	env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
			computed = append(computed, in.SubscriptionIDs)
			return &models.ComputeARRBatchResult{ProcessedCount: len(in.SubscriptionIDs)}, nil
		},
	)

	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:       "t1",
		EnvironmentID:  "e1",
		Scope:          types.ARRComputeScopeReplay,
		ARRCalcVersion: 1,
		WindowStart:    &start,
		WindowEnd:      &end,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var res models.ARRComputeResult
	require.NoError(t, env.GetWorkflowResult(&res))
	require.Equal(t, 6, res.ProcessedCount)
	require.Empty(t, res.FailedIDs)
	require.Equal(t, [][]string{
		{"sub_1", "sub_2"},
		{"sub_3"},
		{"sub_10", "sub_11"},
		{"sub_20"},
	}, computed)
	env.AssertExpectations(t)
}

func TestARRCompute_ReplayFailsWhenAnySubscriptionFails(t *testing.T) {
	env := newARRTestEnv()
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	env.OnActivity(ActivityResolveARRReplayTargets, mock.Anything, mock.Anything).Return(&models.ResolveARRReplayTargetsResult{
		SubscriptionIDs: []string{"sub_1", "sub_2"},
		HasMore:         false,
	}, nil).Once()
	env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(&models.ComputeARRBatchResult{
		ProcessedCount: 2,
		FailedIDs:      []string{"sub_2"},
	}, nil).Once()

	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:       "t1",
		EnvironmentID:  "e1",
		Scope:          types.ARRComputeScopeReplay,
		ARRCalcVersion: 1,
		WindowStart:    &start,
		WindowEnd:      &end,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
}

func TestARRCompute_PlanScopeFailsWhenAnySubscriptionFails(t *testing.T) {
	env := newARRTestEnv()
	env.OnActivity(ActivityListARRSubscriptions, mock.Anything, mock.Anything).Return(&models.ListARRSubscriptionsResult{
		SubscriptionIDs: []string{"sub_1", "sub_2"},
	}, nil).Once()
	env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(&models.ComputeARRBatchResult{
		ProcessedCount: 2,
		FailedIDs:      []string{"sub_2"},
	}, nil).Once()

	env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
		TenantID:       "t1",
		EnvironmentID:  "e1",
		Scope:          types.ARRComputeScopePlan,
		ScopeID:        "plan_1",
		ARRCalcVersion: 1,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "ARR plan failed for one or more subscriptions")
}

func TestARRCompute_ReplayValidationErrors(t *testing.T) {
	t1 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		start *time.Time
		end   *time.Time
	}{
		{name: "missing window_start", start: nil, end: &t2},
		{name: "missing window_end", start: &t1, end: nil},
		{name: "window_end equals window_start", start: &t1, end: &t1},
		{name: "window_end before window_start", start: &t2, end: &t1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newARRTestEnv()
			env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
				TenantID:      "t1",
				EnvironmentID: "e1",
				Scope:         types.ARRComputeScopeReplay,
				WindowStart:   tc.start,
				WindowEnd:     tc.end,
			})
			require.True(t, env.IsWorkflowCompleted())
			require.Error(t, env.GetWorkflowError())
			env.AssertNotCalled(t, ActivityResolveARRReplayTargets, mock.Anything, mock.Anything)
		})
	}
}

func TestARRCompute_ReplayContinueAsNew(t *testing.T) {
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	t.Run("mid-events preserves window and bulk targets", func(t *testing.T) {
		env := newARRTestEnv()
		pageNum := 0
		env.OnActivity(ActivityResolveARRReplayTargets, mock.Anything, mock.Anything).Return(
			func(_ context.Context, _ models.ResolveARRReplayTargetsInput) (*models.ResolveARRReplayTargetsResult, error) {
				pageNum++
				var bulk []models.ARRReplayBulkTarget
				if pageNum == 1 || pageNum == 2 {
					bulk = []models.ARRReplayBulkTarget{{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"}}
				}
				return &models.ResolveARRReplayTargetsResult{
					BulkTargets: bulk,
					NextCursor:  fmt.Sprintf("ev_%04d", pageNum),
					HasMore:     true,
				}, nil
			},
		)

		env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
			TenantID:       "t1",
			EnvironmentID:  "e1",
			Scope:          types.ARRComputeScopeReplay,
			ARRCalcVersion: 1,
			WindowStart:    &start,
			WindowEnd:      &end,
		})

		var canErr *workflow.ContinueAsNewError
		require.ErrorAs(t, env.GetWorkflowError(), &canErr)
		var nextIn models.ARRComputeInput
		require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(canErr.Input, &nextIn))
		require.Equal(t, "ev_0050", nextIn.Cursor)
		require.False(t, nextIn.ReplayEventsDone)
		require.Equal(t, []models.ARRReplayBulkTarget{{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"}}, nextIn.ReplayBulkTargets)
		require.Equal(t, &start, nextIn.WindowStart)
		require.Equal(t, &end, nextIn.WindowEnd)
	})

	t.Run("mid-bulk targets preserves remaining targets and cursor", func(t *testing.T) {
		env := newARRTestEnv()
		pageNum := 0
		env.OnActivity(ActivityListARRSubscriptions, mock.Anything, mock.Anything).Return(
			func(_ context.Context, in models.ListARRSubscriptionsInput) (*models.ListARRSubscriptionsResult, error) {
				pageNum++
				id := fmt.Sprintf("sub_%04d", pageNum)
				return &models.ListARRSubscriptionsResult{
					SubscriptionIDs: []string{id},
					NextCursor:      id,
					HasMore:         true,
				}, nil
			},
		)
		env.OnActivity(ActivityComputeARRBatch, mock.Anything, mock.Anything).Return(
			func(_ context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
				return &models.ComputeARRBatchResult{ProcessedCount: len(in.SubscriptionIDs)}, nil
			},
		)

		targets := []models.ARRReplayBulkTarget{
			{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"},
			{Scope: types.ARRComputeScopeAddon, ScopeID: "addon_1"},
		}
		env.ExecuteWorkflow(ARRCompute, models.ARRComputeInput{
			TenantID:          "t1",
			EnvironmentID:     "e1",
			Scope:             types.ARRComputeScopeReplay,
			ARRCalcVersion:    1,
			WindowStart:       &start,
			WindowEnd:         &end,
			ReplayEventsDone:  true,
			ReplayBulkTargets: targets,
			ProcessedCount:    5,
		})

		var canErr *workflow.ContinueAsNewError
		require.ErrorAs(t, env.GetWorkflowError(), &canErr)
		var nextIn models.ARRComputeInput
		require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(canErr.Input, &nextIn))
		require.Equal(t, "sub_0050", nextIn.Cursor)
		require.True(t, nextIn.ReplayEventsDone)
		require.Equal(t, targets, nextIn.ReplayBulkTargets)
		require.Equal(t, 55, nextIn.ProcessedCount)
	})
}

type backfillAllARRStub struct {
	service.ARRService
	started []string
}

func (s *backfillAllARRStub) ListEnabledEnvironments(context.Context) ([]types.TenantEnvironment, error) {
	return []types.TenantEnvironment{{TenantID: "t1", EnvironmentID: "e1"}, {TenantID: "t2", EnvironmentID: "e2"}}, nil
}

func (s *backfillAllARRStub) StartBackfill(ctx context.Context, force bool) (string, bool, error) {
	s.started = append(s.started, fmt.Sprintf("%s/%s/%t", types.GetTenantID(ctx), types.GetEnvironmentID(ctx), force))
	return "", true, nil
}

func TestARRBackfillWorkflow_StartsEveryEnabledEnvironment(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	stub := &backfillAllARRStub{}
	env.RegisterActivity(arractivities.NewARRActivities(nil, nil, stub, logger.NewNoopLogger()).StartARRBackfills)

	env.ExecuteWorkflow(ARRBackfillWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{"t1/e1/false", "t2/e2/false"}, stub.started)
}
