package ent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	flexent "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/systemevent"
	domainsystemevent "github.com/flexprice/flexprice/internal/domain/systemevent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// SystemEventRepository persists rows into the system_events table.
type SystemEventRepository struct {
	client postgres.IClient
}

func NewSystemEventRepository(client postgres.IClient) *SystemEventRepository {
	return &SystemEventRepository{client: client}
}

// GetByID returns a system_events row only when id matches tenant and environment.
func (r *SystemEventRepository) GetByID(ctx context.Context, tenantID, environmentID, id string) (*flexent.SystemEvent, error) {
	return r.client.Reader(ctx).SystemEvent.Query().
		Where(
			systemevent.IDEQ(id),
			systemevent.TenantIDEQ(tenantID),
			systemevent.EnvironmentIDEQ(environmentID),
		).
		Only(ctx)
}

// ListStaleUndeliveredWebhooks returns system_events rows that were consumed but never
// delivered (no published_at / webhook_message_id), with created_at strictly before olderThan.
// Results are ordered by created_at ascending. Pass limit > 0 (caller caps page size).
func (r *SystemEventRepository) ListStaleUndeliveredWebhooks(ctx context.Context, params domainsystemevent.ListStaleUndeliveredWebhooksParams) ([]*flexent.SystemEvent, error) {
	if params.Limit <= 0 {
		return nil, nil
	}
	if params.MaxAttempts <= 0 {
		params.MaxAttempts = 5
	}
	preds := []predicate.SystemEvent{
		systemevent.WebhookMessageIDIsNil(),
		systemevent.PublishedAtIsNil(),
		systemevent.CreatedAtLT(params.OlderThan),
		systemevent.EventNameNotNil(),
		systemevent.EventNameNEQ(""),
		systemevent.FailureCountLT(params.MaxAttempts),
	}
	if len(params.ExcludedTenants) > 0 {
		preds = append(preds, systemevent.TenantIDNotIn(params.ExcludedTenants...))
	}
	if len(params.AllowedEventTypes) > 0 {
		preds = append(preds, systemevent.EventNameIn(params.AllowedEventTypes...))
	}
	return r.client.Reader(ctx).SystemEvent.Query().
		Where(preds...).
		Order(flexent.Desc(systemevent.FieldCreatedAt)).
		Limit(params.Limit).
		All(ctx)
}

// ListByWindow returns system_events rows for the ctx tenant and environment with created_at in [from, to)
// and event_name in eventNames, ordered by id ascending after afterID.
func (r *SystemEventRepository) ListByWindow(ctx context.Context, from, to time.Time, eventNames []types.WebhookEventName, afterID string, limit int) ([]*flexent.SystemEvent, error) {
	if limit <= 0 || len(eventNames) == 0 || !to.After(from) {
		return nil, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span := StartRepositorySpan(ctx, "system_event", "list_by_window", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"limit":          limit,
	})
	defer FinishSpan(span)

	preds := []predicate.SystemEvent{
		systemevent.TenantIDEQ(tenantID),
		systemevent.EnvironmentIDEQ(environmentID),
		systemevent.CreatedAtGTE(from),
		systemevent.CreatedAtLT(to),
		systemevent.EventNameIn(eventNames...),
	}
	if afterID != "" {
		preds = append(preds, systemevent.IDGT(afterID))
	}

	rows, err := r.client.Reader(ctx).SystemEvent.Query().
		Where(preds...).
		Order(flexent.Asc(systemevent.FieldID)).
		Limit(limit).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list system events").
			WithReportableDetails(map[string]interface{}{
				"tenant_id":      tenantID,
				"environment_id": environmentID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return rows, nil
}

// OnConsumed creates a full system_events row when the consumer reads the Kafka message.
// All fields are populated from the event — only webhook_message_id and published_at are left
// empty until the webhook is actually delivered (see OnDelivered).
func (r *SystemEventRepository) OnConsumed(ctx context.Context, event *types.WebhookEvent) error {
	if event == nil || event.ID == "" {
		return nil
	}

	payloadMap, err := toPayloadMap(event.Payload)
	if err != nil {
		return err
	}

	client := r.client.Writer(ctx)
	now := clock.Now()

	err = client.SystemEvent.Create().
		SetID(event.ID).
		SetTenantID(event.TenantID).
		SetEnvironmentID(event.EnvironmentID).
		SetEventName(string(event.EventName)).
		SetEntityType(string(event.EntityType)).
		SetEntityID(event.EntityID).
		SetPayload(payloadMap).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		SetCreatedBy(event.UserID).
		SetUpdatedBy(event.UserID).
		Exec(ctx)
	if err == nil {
		return nil
	}
	if !flexent.IsConstraintError(err) {
		return err
	}

	// Row already exists (created by another consumer process with stale code).
	// Overwrite entity_type / entity_id so the correct values win.
	updateQ := client.SystemEvent.UpdateOneID(event.ID).SetUpdatedAt(now)
	if event.EventName != "" {
		updateQ = updateQ.SetEventName(string(event.EventName))
	}
	if event.EntityType != "" {
		updateQ = updateQ.SetEntityType(string(event.EntityType))
	}
	if event.EntityID != "" {
		updateQ = updateQ.SetEntityID(event.EntityID)
	}
	if payloadMap != nil {
		updateQ = updateQ.SetPayload(payloadMap)
	}
	return updateQ.Exec(ctx)
}

// OnDelivered stamps webhook_message_id and published_at once the webhook has been sent.
// webhookMessageID is the Svix msg_… id; nil for native HTTP delivery.
func (r *SystemEventRepository) OnDelivered(ctx context.Context, eventID string, webhookMessageID *string) error {
	if eventID == "" {
		return nil
	}

	client := r.client.Writer(ctx)
	now := clock.Now()

	return client.SystemEvent.UpdateOneID(eventID).
		SetUpdatedAt(now).
		SetNillableWebhookMessageID(webhookMessageID).
		SetPublishedAt(now).
		Exec(ctx)
}

// OnFailed records the reason a webhook delivery failed. It overwrites any
// previous failure_reason and never clears it — not even on later success.
func (r *SystemEventRepository) OnFailed(ctx context.Context, eventID, reason string) error {
	if eventID == "" {
		return nil
	}
	return r.client.Writer(ctx).SystemEvent.UpdateOneID(eventID).
		SetUpdatedAt(clock.Now()).
		SetFailureReason(reason).
		AddFailureCount(1).
		Exec(ctx)
}

func toPayloadMap(raw json.RawMessage) (map[string]interface{}, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}
