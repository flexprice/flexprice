package cron

import (
	"context"
	"testing"
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func recognizeRevenueStub(_ context.Context, _ cronModels.RecognizeRevenueActivityInput) error {
	return nil
}

// unitsFailed is what an activity returns when some of its units failed.
var unitsFailed = temporal.NewNonRetryableApplicationError("revenue recognition units failed", "UnitFailures", nil)

func TestRevenueRecognitionWorkflow(t *testing.T) {
	start := time.Date(2026, 2, 1, 4, 0, 0, 0, time.UTC)
	week := start.Add(-recognitionBillingLookback)
	tests := []struct {
		name         string
		in           cronModels.RevenueRecognitionInput
		since        time.Time
		billingSince time.Time
		billingErr   error
	}{
		{"billing window is the last week", cronModels.RevenueRecognitionInput{}, week, week, nil},
		{"an explicit Since wins, even zero", cronModels.RevenueRecognitionInput{Since: &time.Time{}}, time.Time{}, time.Time{}, nil},
		{"a recalculation reposts all billing", cronModels.RevenueRecognitionInput{Recalculate: true, ContractID: "contract_1"}, week, time.Time{}, nil},
		{"failed billing still recognizes, and fails the run", cronModels.RevenueRecognitionInput{}, week, week, unitsFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.SetStartTime(start)
			env.RegisterActivityWithOptions(recognizeRevenueStub, activity.RegisterOptions{Name: ActivityReconcileBilling})
			env.RegisterActivityWithOptions(recognizeRevenueStub, activity.RegisterOptions{Name: ActivityRecognizeRevenue})

			var billing, got cronModels.RecognizeRevenueActivityInput
			env.OnActivity(ActivityReconcileBilling, mock.Anything, mock.MatchedBy(func(in cronModels.RecognizeRevenueActivityInput) bool {
				billing = in
				return true
			})).Return(tt.billingErr)
			env.OnActivity(ActivityRecognizeRevenue, mock.Anything, mock.MatchedBy(func(in cronModels.RecognizeRevenueActivityInput) bool {
				got = in
				return true
			})).Return(nil)

			env.ExecuteWorkflow(RevenueRecognitionWorkflow, tt.in)
			require.True(t, env.IsWorkflowCompleted())
			if tt.billingErr != nil {
				require.ErrorContains(t, env.GetWorkflowError(), "units failed")
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			require.True(t, tt.since.Equal(got.Since), "since: want %s, got %s", tt.since, got.Since)
			require.True(t, start.Equal(got.AsOf), "as of the run time, got %s", got.AsOf)
			require.True(t, tt.billingSince.Equal(billing.Since), "billing since: want %s, got %s", tt.billingSince, billing.Since)
			require.Equal(t, tt.in.ContractID, billing.ContractID)
		})
	}
}

func backfillRevenueStub(_ context.Context, _ cronModels.BackfillRevenueActivityInput) error {
	return nil
}

func TestRevenueRecognitionBackfillWorkflow(t *testing.T) {
	start := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		syncErr error
	}{
		{"sync, then billing, then recognition", nil},
		{"a failed sync still posts billing and recognizes, and fails the run", unitsFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.SetStartTime(start)
			env.RegisterActivityWithOptions(backfillRevenueStub, activity.RegisterOptions{Name: ActivityBackfillRevenue})
			env.RegisterActivityWithOptions(recognizeRevenueStub, activity.RegisterOptions{Name: ActivityReconcileBilling})
			env.RegisterActivityWithOptions(recognizeRevenueStub, activity.RegisterOptions{Name: ActivityRecognizeRevenue})

			var order []string
			var sync cronModels.BackfillRevenueActivityInput
			var billing, recognize cronModels.RecognizeRevenueActivityInput
			env.OnActivity(ActivityBackfillRevenue, mock.Anything, mock.MatchedBy(func(in cronModels.BackfillRevenueActivityInput) bool {
				sync, order = in, append(order, ActivityBackfillRevenue)
				return true
			})).Return(tt.syncErr)
			env.OnActivity(ActivityReconcileBilling, mock.Anything, mock.MatchedBy(func(in cronModels.RecognizeRevenueActivityInput) bool {
				billing, order = in, append(order, ActivityReconcileBilling)
				return true
			})).Return(nil)
			env.OnActivity(ActivityRecognizeRevenue, mock.Anything, mock.MatchedBy(func(in cronModels.RecognizeRevenueActivityInput) bool {
				recognize, order = in, append(order, ActivityRecognizeRevenue)
				return true
			})).Return(nil)

			env.ExecuteWorkflow(RevenueRecognitionBackfillWorkflow, cronModels.RevenueRecognitionBackfillInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
			require.True(t, env.IsWorkflowCompleted())
			if tt.syncErr != nil {
				require.ErrorContains(t, env.GetWorkflowError(), "units failed")
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			require.Equal(t, []string{ActivityBackfillRevenue, ActivityReconcileBilling, ActivityRecognizeRevenue}, order, "sync, then billing, then recognition")
			require.Equal(t, cronModels.BackfillRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_1"}, sync)
			want := cronModels.RecognizeRevenueActivityInput{AsOf: start, TenantID: "tenant_1", EnvironmentID: "env_1"}
			require.True(t, start.Equal(recognize.AsOf), "as of the workflow start, got %s", recognize.AsOf)
			recognize.AsOf, billing.AsOf = start, start
			require.Equal(t, want, billing, "all billing, since zero")
			require.Equal(t, want, recognize, "every unit, since zero")
		})
	}
}
