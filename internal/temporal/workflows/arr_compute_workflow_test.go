package workflows

import (
	"context"
	"fmt"
	"sync"
	"testing"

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

func newARRTestEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(listARRSubscriptionsStub, activity.RegisterOptions{Name: ActivityListARRSubscriptions})
	env.RegisterActivityWithOptions(computeARRBatchStub, activity.RegisterOptions{Name: ActivityComputeARRBatch})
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
	require.NoError(t, env.GetWorkflowError())

	var res models.ARRComputeResult
	require.NoError(t, env.GetWorkflowResult(&res))
	require.Equal(t, 650, res.ProcessedCount)
	require.Equal(t, []string{"sub_0101"}, res.FailedIDs)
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
