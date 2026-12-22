package cron

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestAnalyticsBackfillWorkflow(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := models.AnalyticsBackfill{TenantID: "tenant", EnvironmentID: "env"}
	scope := models.AnalyticsBackfillScope{AnalyticsBackfill: in, ConfigID: "config", Version: 2, Cutover: day.Add(time.Hour)}
	for _, fail := range []bool{false, true} {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.SetStartTime(scope.Cutover.Add(time.Hour))
		env.RegisterWorkflow(AnalyticsRollupRebuildWorkflow)
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfill) (models.AnalyticsBackfillScope, error) {
			if arg != in {
				return scope, errors.New("incorrect tenant or environment")
			}
			return scope, nil
		}, activity.RegisterOptions{Name: "LoadAnalyticsBackfillScope"})
		days := func(_ context.Context, arg models.AnalyticsBackfillScope) ([]time.Time, error) {
			if arg != scope || env.Now().Before(scope.Cutover.Add(time.Hour)) {
				return nil, errors.New("unexpected scope or early start")
			}
			return []time.Time{day}, nil
		}
		env.RegisterActivityWithOptions(days, activity.RegisterOptions{Name: "AnalyticsBackfillDays"})
		env.RegisterActivityWithOptions(days, activity.RegisterOptions{Name: "AnalyticsRollupDays"})
		attempts := 0
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillScope, date time.Time) error {
			attempts++
			if attempts == 1 {
				return errors.New("lost acknowledgement")
			}
			if arg != scope || !date.Equal(day) {
				return errors.New("wrong day")
			}
			return nil
		}, activity.RegisterOptions{Name: "BackfillAnalyticsDay"})
		rebuilt, published := false, false
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillScope, date time.Time) error {
			if fail || arg != scope || !date.Equal(day) || env.Now().Before(day.Add(50*time.Hour)) {
				return errors.New("rebuild failed")
			}
			rebuilt = true
			return nil
		}, activity.RegisterOptions{Name: "RebuildAnalyticsPartition"})
		env.RegisterActivityWithOptions(func(_ context.Context, arg models.AnalyticsBackfillScope) error {
			published = true
			if !rebuilt || arg != scope {
				return errors.New("premature publication")
			}
			return nil
		}, activity.RegisterOptions{Name: "PublishAnalyticsBackfill"})
		env.ExecuteWorkflow(AnalyticsBackfillWorkflow, in)
		require.Equal(t, 2, attempts)
		require.Equal(t, fail, env.GetWorkflowError() != nil)
		require.Equal(t, !fail, published)
	}
}

func TestAnalyticsBackfillWorkflowRejectsEarlyStart(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	cutover := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC)
	start := cutover.Add(time.Hour - time.Second)
	env.SetStartTime(start)
	env.RegisterActivityWithOptions(func(_ context.Context, in models.AnalyticsBackfill) (models.AnalyticsBackfillScope, error) {
		return models.AnalyticsBackfillScope{AnalyticsBackfill: in, ConfigID: "config", Version: 1, Cutover: cutover}, nil
	}, activity.RegisterOptions{Name: "LoadAnalyticsBackfillScope"})
	env.ExecuteWorkflow(AnalyticsBackfillWorkflow, models.AnalyticsBackfill{TenantID: "tenant", EnvironmentID: "env"})
	var err *temporal.ApplicationError
	require.ErrorAs(t, env.GetWorkflowError(), &err)
	require.True(t, err.NonRetryable())
	require.Equal(t, "BackfillTooEarly", err.Type())
	require.Contains(t, err.Message(), "2026-01-01T11:15:00Z")
	require.True(t, env.Now().Before(cutover.Add(time.Hour)))
}
