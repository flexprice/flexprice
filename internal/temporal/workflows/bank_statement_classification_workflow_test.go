package workflows

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func identifyBankStatementStub(context.Context, models.BankStatementClassificationWorkflowInput) (models.IdentifyBankStatementCustomersResult, error) {
	return models.IdentifyBankStatementCustomersResult{}, nil
}

func classifyBankStatementStub(context.Context, models.BankStatementClassificationWorkflowInput) error {
	return nil
}

func TestBankStatementClassificationWorkflow(t *testing.T) {
	input := models.BankStatementClassificationWorkflowInput{
		TenantID: "tenant_1", EnvironmentID: "env_1", FileSHA256: "abc", StartedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), Lines: 450,
	}
	tests := []struct {
		name        string
		batches     []int
		identifyErr error
		classifyErr error
		identified  int
		classified  bool
		wantErr     string
	}{
		{"the AI reads batch after batch, then the rules run once", []int{200, 200, 50, 0}, nil, nil, 4, true, ""},
		{"a file with every customer known goes straight to the rules", []int{0}, nil, nil, 1, true, ""},
		{"a failed batch fails the run before the rules", []int{200}, temporal.NewNonRetryableApplicationError("ai down", "BankStatementClassificationError", nil), nil, 1, false, "ai down"},
		{"a failed classification fails the run", []int{0}, nil, temporal.NewNonRetryableApplicationError("db down", "BankStatementClassificationError", nil), 1, true, "db down"},
		{"a batch that never empties stops at the round cap, then the rules run", slices.Repeat([]int{1}, maxIdentifyRounds+1), nil, nil, maxIdentifyRounds, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(identifyBankStatementStub, activity.RegisterOptions{Name: ActivityIdentifyBankStatementLines})
			env.RegisterActivityWithOptions(classifyBankStatementStub, activity.RegisterOptions{Name: ActivityClassifyBankStatement})

			identified, classified := 0, false
			env.OnActivity(ActivityIdentifyBankStatementLines, mock.Anything, input).Return(
				func(context.Context, models.BankStatementClassificationWorkflowInput) (models.IdentifyBankStatementCustomersResult, error) {
					batch := tt.batches[identified]
					identified++
					if tt.identifyErr != nil {
						return models.IdentifyBankStatementCustomersResult{}, tt.identifyErr
					}
					return models.IdentifyBankStatementCustomersResult{Identified: batch}, nil
				})
			env.OnActivity(ActivityClassifyBankStatement, mock.Anything, input).Return(
				func(context.Context, models.BankStatementClassificationWorkflowInput) error {
					classified = true
					return tt.classifyErr
				})

			env.ExecuteWorkflow(BankStatementClassificationWorkflow, input)
			require.True(t, env.IsWorkflowCompleted())
			if tt.wantErr != "" {
				require.ErrorContains(t, env.GetWorkflowError(), tt.wantErr)
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			require.Equal(t, tt.identified, identified)
			require.Equal(t, tt.classified, classified)
		})
	}
}

func TestBankStatementClassificationWorkflowID(t *testing.T) {
	input := models.BankStatementClassificationWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1", FileSHA256: "abc"}
	require.Equal(t, "bank-statement-classification-tenant_1-env_1-abc", input.WorkflowID())
	require.Equal(t, WorkflowBankStatementClassification, "BankStatementClassificationWorkflow")
}
