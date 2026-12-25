package workflows

import (
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
)

func TestPaddleInvoicePullSyncWorkflow_ValidationError(t *testing.T) {
	ts := &testsuite.WorkflowTestSuite{}
	env := ts.NewTestWorkflowEnvironment()

	input := models.PaddleInvoicePullSyncWorkflowInput{
		InvoiceID:     "",
		TenantID:      "tenant_001",
		EnvironmentID: "env_001",
	}

	env.ExecuteWorkflow(PaddleInvoicePullSyncWorkflow, input)

	require.True(t, env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invoice_id is required")
}
