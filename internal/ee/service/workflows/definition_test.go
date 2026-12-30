package workflows

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestRequireAutomation_HidesPlaybooks(t *testing.T) {
	require.NoError(t, requireAutomation(&workflow.WorkflowDefinition{
		ID:              "wf_1",
		WorkflowUseCase: types.WorkflowUseCaseAutomation,
	}, "wf_1"))

	err := requireAutomation(&workflow.WorkflowDefinition{
		ID:              "wf_2",
		WorkflowUseCase: types.WorkflowUseCaseDunningPlaybook,
	}, "wf_2")
	require.Error(t, err)
	require.True(t, ierr.IsNotFound(err))
}
