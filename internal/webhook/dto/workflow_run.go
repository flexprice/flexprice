package webhookDto

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/workflowdefinition"
	"github.com/flexprice/flexprice/internal/domain/workflowrun"
	"github.com/flexprice/flexprice/internal/types"
)

type InternalWorkflowRunEvent struct {
	WorkflowRunID string `json:"workflow_run_id"`
	TenantID      string `json:"tenant_id"`
}

// WorkflowRunWebhookPayload is the body of workflow_run.completed and workflow_run.failed.
type WorkflowRunWebhookPayload struct {
	EventType   types.WebhookEventName `json:"event_type"`
	WorkflowRun WorkflowRunSummary     `json:"workflow_run"`
}

// WorkflowRunSummary is a run's outcome; step results come from GET /workflows/runs/{id}.
type WorkflowRunSummary struct {
	ID                          string                  `json:"id"`
	WorkflowDefinitionID        string                  `json:"workflow_definition_id"`
	WorkflowDefinitionLookupKey string                  `json:"workflow_definition_lookup_key"`
	WorkflowDefinitionVersionID string                  `json:"workflow_definition_version_id"`
	Status                      types.WorkflowRunStatus `json:"status"`
	IdempotencyKey              string                  `json:"idempotency_key"`
	Error                       *types.WorkflowRunError `json:"error"`
	StartedAt                   *time.Time              `json:"started_at"`
	CompletedAt                 *time.Time              `json:"completed_at"`
}

func NewWorkflowRunWebhookPayload(run *workflowrun.Run, f *workflowdefinition.WorkflowDefinition, eventType types.WebhookEventName) *WorkflowRunWebhookPayload {
	return &WorkflowRunWebhookPayload{
		EventType: eventType,
		WorkflowRun: WorkflowRunSummary{
			ID:                          run.ID,
			WorkflowDefinitionID:        run.WorkflowDefinitionID,
			WorkflowDefinitionLookupKey: f.LookupKey,
			WorkflowDefinitionVersionID: run.WorkflowDefinitionVersionID,
			Status:                      run.RunStatus,
			IdempotencyKey:              run.IdempotencyKey,
			Error:                       run.Failure(),
			StartedAt:                   run.StartedAt,
			CompletedAt:                 run.CompletedAt,
		},
	}
}
