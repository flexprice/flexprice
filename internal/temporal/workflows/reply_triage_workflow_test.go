package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestReplyTriageWorkflow(t *testing.T) {
	input := models.ReplyTriageWorkflowInput{EmailLogID: "elog_1", TenantID: "tenant_001", EnvironmentID: "env_001"}
	for _, tt := range []struct {
		name         string
		failures     int
		err          error
		wantAttempts int
		wantFallback bool
	}{
		{name: "reads the reply", wantAttempts: 1},
		{name: "recovers on a retry", failures: 2, wantAttempts: 3},
		{name: "falls back after four attempts", failures: 1000, wantAttempts: 4, wantFallback: true},
		{name: "falls back at once on a malformed answer", failures: 1000, wantAttempts: 1, wantFallback: true,
			err: temporal.NewNonRetryableApplicationError("malformed", "ReplyTriageError", nil)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			attempts, failures, fallbacks := 0, tt.failures, 0
			env.RegisterActivityWithOptions(func(context.Context, models.ReplyTriageWorkflowInput) error { return nil },
				activity.RegisterOptions{Name: ActivitySuggestReply})
			env.RegisterActivityWithOptions(func(context.Context, models.ReplyTriageWorkflowInput) error { return nil },
				activity.RegisterOptions{Name: ActivityRecordReplyFallback})
			env.OnActivity(ActivitySuggestReply, mock.Anything, input).Return(func(context.Context, models.ReplyTriageWorkflowInput) error {
				attempts++
				if failures > 0 {
					failures--
					if tt.err != nil {
						return tt.err
					}
					return errors.New("provider timed out")
				}
				return nil
			})
			env.OnActivity(ActivityRecordReplyFallback, mock.Anything, input).Return(
				func(context.Context, models.ReplyTriageWorkflowInput) error { fallbacks++; return nil })

			env.ExecuteWorkflow(ReplyTriageWorkflow, input)
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tt.wantAttempts, attempts)
			require.Equal(t, tt.wantFallback, fallbacks == 1)
		})
	}
}
