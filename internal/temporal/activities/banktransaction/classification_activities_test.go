package banktransaction

import (
	"context"
	"testing"

	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

type classifyFileStub struct {
	banktransactionsvc.BankTransactionService
	err            error
	moreWork       bool
	gotTenantID    string
	gotEnvID       string
	gotForceWriter bool
}

func (s *classifyFileStub) ClassifyFile(context.Context, string) error { return s.err }

func (s *classifyFileStub) Rematch(ctx context.Context) (bool, error) {
	s.gotTenantID = types.GetTenantID(ctx)
	s.gotEnvID = types.GetEnvironmentID(ctx)
	s.gotForceWriter = types.ShouldForceWriter(ctx)
	return s.moreWork, s.err
}

// A failure that fails the same way on every attempt stops the retries; a transient one is retried.
func TestClassifyBankStatementRetries(t *testing.T) {
	input := models.BankStatementClassificationWorkflowInput{FileSHA256: "sha", TenantID: "tenant_001", EnvironmentID: "env_001"}
	for _, tt := range []struct {
		name          string
		err           error
		wantRetryable bool
	}{
		{name: "no AI credit", err: ierr.NewError("openrouter api request failed").Mark(ierr.ErrServiceUnavailable)},
		{name: "refused request", err: ierr.NewError("openrouter api request failed").Mark(ierr.ErrInvalidOperation)},
		{name: "rate limited", err: ierr.NewError("openrouter api request failed").Mark(ierr.ErrTooManyRequests), wantRetryable: true},
		{name: "server error", err: ierr.NewError("openrouter api request failed").Mark(ierr.ErrHTTPClient), wantRetryable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(NewClassificationActivities(&classifyFileStub{err: tt.err}))
			_, err := env.ExecuteActivity("ClassifyBankStatement", input)
			require.Error(t, err)
			var appErr *temporal.ApplicationError
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, tt.wantRetryable, !appErr.NonRetryable())
		})
	}
}

func TestRematchBankTransactionsActivity(t *testing.T) {
	t.Run("scopes tenant, environment and force-writer and returns moreWork", func(t *testing.T) {
		stub := &classifyFileStub{moreWork: true}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		env.RegisterActivity(NewClassificationActivities(stub))
		val, err := env.ExecuteActivity("RematchBankTransactions", models.BankTransactionRematchWorkflowInput{
			TenantID:      "tenant_001",
			EnvironmentID: "env_001",
		})
		require.NoError(t, err)
		var moreWork bool
		require.NoError(t, val.Get(&moreWork))
		require.True(t, moreWork)
		require.Equal(t, "tenant_001", stub.gotTenantID)
		require.Equal(t, "env_001", stub.gotEnvID)
		require.True(t, stub.gotForceWriter)
	})

	t.Run("invalid input fails non-retryably", func(t *testing.T) {
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		env.RegisterActivity(NewClassificationActivities(&classifyFileStub{}))
		_, err := env.ExecuteActivity("RematchBankTransactions", models.BankTransactionRematchWorkflowInput{TenantID: "tenant_001"})
		require.Error(t, err)
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		require.True(t, appErr.NonRetryable())
	})
}
