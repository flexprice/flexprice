package workflows

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestRunService_DoesNotServeDunningRuns(t *testing.T) {
	ctx := testutil.SetupContext()
	defs := testutil.NewInMemoryWorkflowDefinitionStore()
	versions := testutil.NewInMemoryWorkflowDefinitionVersionStore()
	runs := testutil.NewInMemoryWorkflowRunStore()

	def := &workflow.WorkflowDefinition{
		ID:               "wfd_pb",
		LookupKey:        "playbook_wfd_pb",
		Name:             "Playbook",
		CurrentVersionID: "wfdv_pb",
		WorkflowUseCase:  types.WorkflowUseCaseDunningPlaybook,
		Enabled:          true,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, defs.Create(ctx, def))
	done := time.Now()
	require.NoError(t, runs.Create(ctx, &workflow.WorkflowRun{
		ID:                          "wfr_pb",
		WorkflowDefinitionID:        def.ID,
		WorkflowDefinitionVersionID: "wfdv_pb",
		IdempotencyKey:              "dunning:inv_1",
		Input:                       map[string]any{"invoice_id": "inv_1"},
		RunStatus:                   types.WorkflowRunStatusCompleted,
		Output:                      types.WorkflowRunOutput{},
		TemporalWorkflowID:          "dunning-inv_1",
		CompletedAt:                 &done,
		EnvironmentID:               types.GetEnvironmentID(ctx),
		BaseModel:                   types.GetDefaultBaseModel(ctx),
	}))

	cfg := &config.Configuration{}
	cfg.Workflows.Enabled = true
	svc := NewRunService(service.ServiceParams{
		Config:                 cfg,
		WorkflowDefinitionRepo: defs,
		WorkflowVersionRepo:    versions,
		WorkflowRunRepo:        runs,
	})

	list, err := svc.ListRuns(ctx, types.NewWorkflowRunFilter())
	require.NoError(t, err)
	require.Empty(t, list.Items)

	_, err = svc.GetRun(ctx, "wfr_pb", types.Expand{})
	require.Error(t, err)
	require.True(t, ierr.IsNotFound(err))
}
