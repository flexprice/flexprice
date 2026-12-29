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
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestAnalyticsBackfillWorkflow(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	partitionDate := day.Add(-24 * time.Hour) // Local midnight in India falls on the previous UTC date.
	input := models.AnalyticsBackfillConfig{TenantID: "tenant", EnvironmentID: "env"}
	backfillConfig := models.AnalyticsBackfillConfig{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, ConfigID: "config", ConfigVersion: 2, LiveIngestionFrom: day.Add(time.Hour)}
	for _, failure := range []string{"", "rebuild", "insert"} {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.SetStartTime(backfillConfig.LiveIngestionFrom.Add(30 * time.Minute))
		env.RegisterWorkflow(AnalyticsRollupRebuildWorkflow)
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillConfig) (models.AnalyticsBackfillConfig, error) {
			if arg != input {
				return backfillConfig, errors.New("incorrect tenant or environment")
			}
			return backfillConfig, nil
		}, activity.RegisterOptions{Name: "LoadAnalyticsBackfillConfig"})
		meterUsageDays := func(_ context.Context, arg models.AnalyticsBackfillConfig) ([]time.Time, error) {
			if arg != backfillConfig || env.Now().Before(backfillConfig.LiveIngestionFrom.Add(30*time.Minute)) {
				return nil, errors.New("unexpected config or early start")
			}
			return []time.Time{day}, nil
		}
		env.RegisterActivityWithOptions(meterUsageDays, activity.RegisterOptions{Name: "ListMeterUsageDaysToBackfill"})
		env.RegisterActivityWithOptions(func(_ context.Context, _ models.AnalyticsBackfillConfig) ([]time.Time, error) {
			return []time.Time{partitionDate}, nil
		}, activity.RegisterOptions{Name: "ListDailyRollupPartitionsToRebuild"})
		attempts := 0
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillConfig, date time.Time) error {
			attempts++
			if failure == "insert" {
				return errors.New("expanded usage insert failed")
			}
			if attempts == 1 {
				return errors.New("lost acknowledgement")
			}
			if arg != backfillConfig || !date.Equal(day) {
				return errors.New("wrong day")
			}
			return nil
		}, activity.RegisterOptions{Name: "BackfillExpandedMeterUsageForDay"})
		rebuilt, published := false, false
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillConfig, date time.Time) error {
			if failure == "rebuild" || arg != backfillConfig || !date.Equal(partitionDate) || !env.Now().Equal(partitionDate.Add(49*time.Hour)) {
				return errors.New("rebuild failed")
			}
			rebuilt = true
			return nil
		}, activity.RegisterOptions{Name: "RebuildDailyRollupPartition"})
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillConfig) error {
			published = true
			if !rebuilt || arg != backfillConfig {
				return errors.New("premature publication")
			}
			return nil
		}, activity.RegisterOptions{Name: "MarkAnalyticsBackfillComplete"})
		env.ExecuteWorkflow(AnalyticsBackfillWorkflow, input)
		if failure == "insert" {
			require.Equal(t, 3, attempts)
			require.False(t, rebuilt)
		} else {
			require.Equal(t, 2, attempts)
		}
		require.Equal(t, failure != "", env.GetWorkflowError() != nil)
		require.Equal(t, failure == "", published)
	}
}

func TestAnalyticsBackfillWorkflowRejectsEarlyStart(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	cutover := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC)
	start := cutover.Add(30*time.Minute - time.Second)
	env.SetStartTime(start)
	env.RegisterActivityWithOptions(func(_ context.Context, input models.AnalyticsBackfillConfig) (models.AnalyticsBackfillConfig, error) {
		return models.AnalyticsBackfillConfig{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, ConfigID: "config", ConfigVersion: 1, LiveIngestionFrom: cutover}, nil
	}, activity.RegisterOptions{Name: "LoadAnalyticsBackfillConfig"})
	env.ExecuteWorkflow(AnalyticsBackfillWorkflow, models.AnalyticsBackfillConfig{TenantID: "tenant", EnvironmentID: "env"})
	var err *temporal.ApplicationError
	require.ErrorAs(t, env.GetWorkflowError(), &err)
	require.True(t, err.NonRetryable())
	require.Equal(t, "BackfillTooEarly", err.Type())
	require.Contains(t, err.Message(), "2026-01-01T10:45:00Z")
	require.True(t, env.Now().Before(cutover.Add(30*time.Minute)))
}

func TestAnalyticsBackfillWorkflowSkipsCompletedBackfill(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	input := models.AnalyticsBackfillConfig{TenantID: "tenant", EnvironmentID: "env"}
	var activities []string
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activities = append(activities, info.ActivityType.Name)
	})
	env.RegisterActivityWithOptions(func(_ context.Context, config models.AnalyticsBackfillConfig) (models.AnalyticsBackfillConfig, error) {
		config.BackfillComplete = true
		return config, nil
	}, activity.RegisterOptions{Name: "LoadAnalyticsBackfillConfig"})

	env.ExecuteWorkflow(AnalyticsBackfillWorkflow, input)
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{"LoadAnalyticsBackfillConfig"}, activities)
}
