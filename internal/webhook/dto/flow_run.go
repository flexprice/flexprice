package webhookDto

import (
	"time"

	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	"github.com/flexprice/flexprice/internal/types"
)

type InternalFlowRunEvent struct {
	FlowRunID string `json:"flow_run_id"`
	TenantID  string `json:"tenant_id"`
}

// FlowRunWebhookPayload is the body of flow_run.completed and flow_run.failed.
type FlowRunWebhookPayload struct {
	EventType types.WebhookEventName `json:"event_type"`
	FlowRun   FlowRunSummary         `json:"flow_run"`
}

// FlowRunSummary is a run's outcome; step results come from GET /flow-runs/{id}.
type FlowRunSummary struct {
	ID             string              `json:"id"`
	FlowID         string              `json:"flow_id"`
	FlowLookupKey  string              `json:"flow_lookup_key"`
	FlowVersionID  string              `json:"flow_version_id"`
	Status         types.FlowRunStatus `json:"status"`
	IdempotencyKey string              `json:"idempotency_key"`
	Error          *types.FlowRunError `json:"error"`
	StartedAt      *time.Time          `json:"started_at"`
	CompletedAt    *time.Time          `json:"completed_at"`
}

func NewFlowRunWebhookPayload(run *domainFlow.Run, f *domainFlow.Flow, eventType types.WebhookEventName) *FlowRunWebhookPayload {
	return &FlowRunWebhookPayload{
		EventType: eventType,
		FlowRun: FlowRunSummary{
			ID:             run.ID,
			FlowID:         run.FlowID,
			FlowLookupKey:  f.LookupKey,
			FlowVersionID:  run.FlowVersionID,
			Status:         run.RunStatus,
			IdempotencyKey: run.IdempotencyKey,
			Error:          run.Failure(),
			StartedAt:      run.StartedAt,
			CompletedAt:    run.CompletedAt,
		},
	}
}
