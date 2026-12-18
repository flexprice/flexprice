package cron

import (
	"context"
	"testing"
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

func triggerARRReplayStub(_ context.Context, _ time.Time) error {
	return nil
}

func TestARRReplayCron_PassesWorkflowNowAsWindowEnd(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(triggerARRReplayStub, activity.RegisterOptions{Name: ActivityTriggerARRReplay})

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	env.SetStartTime(now)

	var got time.Time
	env.OnActivity(ActivityTriggerARRReplay, mock.Anything, mock.Anything).Return(
		func(_ context.Context, windowEnd time.Time) error {
			got = windowEnd
			return nil
		},
	).Once()

	env.ExecuteWorkflow(ARRReplayCron, cronModels.ARRReplayCronInput{})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, now.Add(-arrReplayWindowLag), got)
	env.AssertExpectations(t)
}
