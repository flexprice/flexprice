package payload

import (
	"context"
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type FlowRunPayloadBuilder struct {
	services *Services
}

func NewFlowRunPayloadBuilder(services *Services) PayloadBuilder {
	return &FlowRunPayloadBuilder{services: services}
}

func (b *FlowRunPayloadBuilder) BuildPayload(ctx context.Context, eventType types.WebhookEventName, data json.RawMessage) (json.RawMessage, error) {
	var parsed webhookDto.InternalFlowRunEvent
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Unable to unmarshal flow run event payload").
			Mark(ierr.ErrInvalidOperation)
	}

	if parsed.FlowRunID == "" || parsed.TenantID == "" {
		return nil, ierr.NewError("invalid data type for flow run event").
			WithHint("Please provide a valid flow run ID and tenant ID").
			WithReportableDetails(map[string]any{
				"flow_run_id": parsed.FlowRunID,
				"tenant_id":   parsed.TenantID,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	run, f, err := b.services.FlowRunService.GetRunForDelivery(types.WithForceWriter(ctx), parsed.FlowRunID)
	if err != nil {
		return nil, err
	}

	return json.Marshal(webhookDto.NewFlowRunWebhookPayload(run, f, eventType))
}
