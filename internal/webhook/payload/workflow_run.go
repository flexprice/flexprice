package payload

import (
	"context"
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type WorkflowRunPayloadBuilder struct {
	services *Services
}

func NewWorkflowRunPayloadBuilder(services *Services) PayloadBuilder {
	return &WorkflowRunPayloadBuilder{services: services}
}

func (b *WorkflowRunPayloadBuilder) BuildPayload(ctx context.Context, eventType types.WebhookEventName, data json.RawMessage) (json.RawMessage, error) {
	var parsed webhookDto.InternalWorkflowRunEvent
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Unable to unmarshal workflow run event payload").
			Mark(ierr.ErrInvalidOperation)
	}

	if parsed.WorkflowRunID == "" || parsed.TenantID == "" {
		return nil, ierr.NewError("invalid data type for workflow run event").
			WithHint("Please provide a valid workflow run ID and tenant ID").
			WithReportableDetails(map[string]any{
				"workflow_run_id": parsed.WorkflowRunID,
				"tenant_id":       parsed.TenantID,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	run, f, err := b.services.WorkflowRunService.GetRunForDelivery(types.WithForceWriter(ctx), parsed.WorkflowRunID)
	if err != nil {
		return nil, err
	}

	return json.Marshal(webhookDto.NewWorkflowRunWebhookPayload(run, f, eventType))
}
