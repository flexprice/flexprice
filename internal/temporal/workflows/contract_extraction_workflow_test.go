package workflows

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func extractContractStub(_ context.Context, _ models.ContractExtractionWorkflowInput) error {
	return nil
}

func markContractExtractionFailedStub(_ context.Context, _ models.MarkContractExtractionFailedInput) error {
	return nil
}

func matchContractCustomerStub(_ context.Context, _ models.ContractExtractionWorkflowInput) error {
	return nil
}

func markCustomerMatchUnavailableStub(_ context.Context, _ models.MarkCustomerMatchUnavailableInput) error {
	return nil
}

func contractExtractionEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(extractContractStub, activity.RegisterOptions{Name: ActivityExtractContract})
	env.RegisterActivityWithOptions(markContractExtractionFailedStub, activity.RegisterOptions{Name: ActivityMarkContractExtractionFailed})
	env.RegisterActivityWithOptions(matchContractCustomerStub, activity.RegisterOptions{Name: ActivityMatchContractCustomer})
	env.RegisterActivityWithOptions(markCustomerMatchUnavailableStub, activity.RegisterOptions{Name: ActivityMarkCustomerMatchUnavailable})
	return env
}

var contractExtractionInput = models.ContractExtractionWorkflowInput{
	ContractID:    "contract_001",
	TenantID:      "tenant_001",
	EnvironmentID: "env_001",
}

func TestContractExtractionWorkflow_Success(t *testing.T) {
	env := contractExtractionEnv()
	env.OnActivity(ActivityExtractContract, mock.Anything, contractExtractionInput).Return(nil).Once()
	env.OnActivity(ActivityMatchContractCustomer, mock.Anything, contractExtractionInput).Return(nil).Once()

	env.ExecuteWorkflow(ContractExtractionWorkflow, contractExtractionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	env.AssertNotCalled(t, ActivityMarkContractExtractionFailed, mock.Anything, mock.Anything)
	env.AssertNotCalled(t, ActivityMarkCustomerMatchUnavailable, mock.Anything, mock.Anything)
}

func TestContractExtractionWorkflow_MatchFailureDoesNotFailExtraction(t *testing.T) {
	env := contractExtractionEnv()
	env.OnActivity(ActivityExtractContract, mock.Anything, contractExtractionInput).Return(nil).Once()
	env.OnActivity(ActivityMatchContractCustomer, mock.Anything, contractExtractionInput).
		Return(temporal.NewApplicationError("The AI provider took too long to respond. Try again.", "ContractCustomerMatchError")).Times(3)
	env.OnActivity(ActivityMarkCustomerMatchUnavailable, mock.Anything, models.MarkCustomerMatchUnavailableInput{
		ContractExtractionWorkflowInput: contractExtractionInput,
		Reason:                          "The AI provider took too long to respond. Try again.",
	}).Return(nil).Once()

	env.ExecuteWorkflow(ContractExtractionWorkflow, contractExtractionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	env.AssertNotCalled(t, ActivityMarkContractExtractionFailed, mock.Anything, mock.Anything)
}

func TestContractExtractionWorkflow_RetriesThenMarksFailed(t *testing.T) {
	env := contractExtractionEnv()
	env.OnActivity(ActivityExtractContract, mock.Anything, contractExtractionInput).
		Return(temporal.NewApplicationError("AI provider rate limit exceeded. Wait and retry.", "ContractExtractionError")).Times(3)
	env.OnActivity(ActivityMarkContractExtractionFailed, mock.Anything, mock.MatchedBy(func(in models.MarkContractExtractionFailedInput) bool {
		return in.ContractID == contractExtractionInput.ContractID && in.Reason == "AI provider rate limit exceeded. Wait and retry."
	})).Return(nil).Once()

	env.ExecuteWorkflow(ContractExtractionWorkflow, contractExtractionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	env.AssertNotCalled(t, ActivityMatchContractCustomer, mock.Anything, mock.Anything)
}

func TestContractExtractionWorkflow_CancelStillMarksFailed(t *testing.T) {
	env := contractExtractionEnv()
	env.OnActivity(ActivityExtractContract, mock.Anything, contractExtractionInput).After(time.Hour).Return(nil)
	env.OnActivity(ActivityMarkContractExtractionFailed, mock.Anything, mock.MatchedBy(func(in models.MarkContractExtractionFailedInput) bool {
		return in.ContractID == contractExtractionInput.ContractID
	})).Return(nil).Once()
	env.RegisterDelayedCallback(env.CancelWorkflow, time.Minute)

	env.ExecuteWorkflow(ContractExtractionWorkflow, contractExtractionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	env.AssertNotCalled(t, ActivityMatchContractCustomer, mock.Anything, mock.Anything)
}
