package cron

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestAnalyticsBackfillWorkflow(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := models.AnalyticsBackfill{TenantID: "t", EnvironmentID: "e", ConfigID: "config", Version: 1, Cutover: day.Add(time.Hour)}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(day)
	days := func(context.Context, models.AnalyticsBackfill) ([]time.Time, error) { return []time.Time{day}, nil }
	env.RegisterActivityWithOptions(days, activity.RegisterOptions{Name: "AnalyticsBackfillDays"})
	env.RegisterActivityWithOptions(days, activity.RegisterOptions{Name: "AnalyticsRollupDays"})
	env.RegisterWorkflow(AnalyticsRollupRebuildWorkflow)
	rebuilt := false
	env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfill) error {
		rebuilt = arg.Day.Equal(day) && !env.Now().Before(day.Add(50*time.Hour))
		return nil
	}, activity.RegisterOptions{Name: "RebuildAnalyticsPartition"})
	attempts := 0
	var checkpoints []string
	env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfill) (*models.AnalyticsCursor, error) {
		attempts++
		if arg.Cursor == nil {
			return &models.AnalyticsCursor{ID: "last"}, nil
		}
		checkpoints = append(checkpoints, arg.Cursor.ID)
		if attempts == 2 {
			return nil, errors.New("lost acknowledgement")
		}
		return nil, nil
	}, activity.RegisterOptions{Name: "BackfillAnalyticsPage"})
	env.ExecuteWorkflow(AnalyticsBackfillWorkflow, in)
	var continuation *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &continuation)
	require.Equal(t, []string{"last", "last"}, checkpoints)
	var verify models.AnalyticsBackfill
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(continuation.Input, &verify))
	require.True(t, rebuilt)
	require.True(t, verify.Verifying)
	require.True(t, verify.Watermark.After(in.Cutover))
	require.Nil(t, verify.Cursor)
	for _, mismatch := range []bool{true, false} {
		env := suite.NewTestWorkflowEnvironment()
		env.SetStartTime(verify.Watermark.Add(time.Minute))
		env.RegisterActivityWithOptions(days, activity.RegisterOptions{Name: "AnalyticsBackfillDays"})
		published := false
		env.RegisterActivityWithOptions(func(context.Context, models.AnalyticsBackfill) error {
			if mismatch {
				return errors.New("mismatch")
			}
			return nil
		}, activity.RegisterOptions{Name: "VerifyAnalyticsDay"})
		env.RegisterActivityWithOptions(func(context.Context, models.AnalyticsBackfill) error { published = true; return nil }, activity.RegisterOptions{Name: "PublishAnalyticsBackfill"})
		env.ExecuteWorkflow(AnalyticsBackfillWorkflow, verify)
		require.Equal(t, mismatch, env.GetWorkflowError() != nil)
		require.Equal(t, !mismatch, published)
	}
}
