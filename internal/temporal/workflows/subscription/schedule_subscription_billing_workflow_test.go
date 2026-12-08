package subscription

import (
	"context"
	"testing"

	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func scheduleBillingStub(_ context.Context, _ subscriptionModels.ScheduleSubscriptionBillingWorkflowInput) (*subscriptionModels.ScheduleSubscriptionBillingWorkflowResult, error) {
	return nil, nil
}

func raiseRenewalInvoicesStub(_ context.Context) error {
	return nil
}

// Renewal invoices are raised after the rollovers are dispatched, and their failure never fails the run.
func TestScheduleSubscriptionBillingWorkflow_RaisesRenewalInvoices(t *testing.T) {
	tests := []struct {
		name       string
		renewalErr error
	}{
		{"renewal invoices raised", nil},
		{"renewal invoice failure is logged", temporal.NewNonRetryableApplicationError("database unavailable", "TransientFailure", nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := &testsuite.WorkflowTestSuite{}
			env := ts.NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(scheduleBillingStub, activity.RegisterOptions{Name: ActivityScheduleBilling})
			env.RegisterActivityWithOptions(raiseRenewalInvoicesStub, activity.RegisterOptions{Name: ActivityRaiseRenewalInvoices})
			env.OnActivity(ActivityScheduleBilling, mock.Anything, mock.Anything).
				Return(&subscriptionModels.ScheduleSubscriptionBillingWorkflowResult{SubscriptionIDs: []string{"sub_1"}}, nil)
			env.OnActivity(ActivityRaiseRenewalInvoices, mock.Anything).Return(tt.renewalErr)

			env.ExecuteWorkflow(ScheduleSubscriptionBillingWorkflow, subscriptionModels.ScheduleSubscriptionBillingWorkflowInput{BatchSize: 10})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			var res subscriptionModels.ScheduleSubscriptionBillingWorkflowResult
			require.NoError(t, env.GetWorkflowResult(&res))
			require.Equal(t, []string{"sub_1"}, res.SubscriptionIDs)
			env.AssertCalled(t, ActivityRaiseRenewalInvoices, mock.Anything)
		})
	}
}
