package ent

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	entsuggestion "github.com/flexprice/flexprice/ent/suggestion"
	"github.com/flexprice/flexprice/internal/clock"
	domainSuggestion "github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type suggestionRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewSuggestionRepository(client postgres.IClient, log *logger.Logger) domainSuggestion.Repository {
	return &suggestionRepository{client: client, log: log}
}

// Create inserts with ON CONFLICT DO NOTHING: a conflict on the per-message unique index inside the caller's
// transaction must not abort it.
func (r *suggestionRepository) Create(ctx context.Context, s *domainSuggestion.StoredSuggestion) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "create_suggestion", map[string]interface{}{"entity_id": s.EntityID})
	defer FinishSpan(span)

	payload, err := json.Marshal(s.Payload)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to save the suggestion").Mark(ierr.ErrValidation)
	}
	var evidence []byte
	if s.Evidence != nil {
		if evidence, err = json.Marshal(s.Evidence); err != nil {
			SetSpanError(span, err)
			return false, ierr.WithError(err).WithHint("Failed to save the suggestion").Mark(ierr.ErrValidation)
		}
	}
	now := clock.Now()
	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		INSERT INTO suggestions (id, tenant_id, environment_id, status, entity_type, entity_id, source_email_log_id,
		                         suggestion_type, source, confidence, evidence, payload, review_status, created_at, updated_at,
		                         created_by, updated_by)
		VALUES ($1, $2, $3, 'published', $4, $5, $6, $7, $8, $9, $10::jsonb, $11::jsonb, $12, $13, $13, $14, $14)
		ON CONFLICT DO NOTHING`,
		s.ID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), s.EntityType, s.EntityID, s.SourceEmailLogID,
		s.SuggestionType, s.Source, s.Confidence, nullableJSON(evidence), payload, s.ReviewStatus, now, types.GetUserID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to save the suggestion")
	}
	n, err := res.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to save the suggestion")
	}
	SetSpanSuccess(span)
	return n > 0, nil
}

func (r *suggestionRepository) Get(ctx context.Context, id string) (*domainSuggestion.StoredSuggestion, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "get_suggestion", map[string]interface{}{"suggestion_id": id})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).Suggestion.Query().
		Where(
			entsuggestion.ID(id),
			entsuggestion.TenantID(types.GetTenantID(ctx)),
			entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entsuggestion.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, suggestionError(err, id)
	}
	SetSpanSuccess(span)
	return storedSuggestionFromEnt(row), nil
}

func (r *suggestionRepository) GetForUpdate(ctx context.Context, id string) (*domainSuggestion.StoredSuggestion, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "get_suggestion_for_update", map[string]interface{}{"suggestion_id": id})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	rows, err := client.QueryContext(ctx,
		`SELECT id FROM suggestions WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to lock the suggestion")
	}
	if _, err := scanOneString(rows, "Failed to lock the suggestion"); err != nil {
		SetSpanError(span, err)
		if ierr.IsNotFound(err) {
			return nil, suggestionError(&ent.NotFoundError{}, id)
		}
		return nil, err
	}
	row, err := client.Suggestion.Query().
		Where(entsuggestion.ID(id), entsuggestion.TenantID(types.GetTenantID(ctx)), entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx))).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, suggestionError(err, id)
	}
	SetSpanSuccess(span)
	return storedSuggestionFromEnt(row), nil
}

func (r *suggestionRepository) Review(ctx context.Context, s *domainSuggestion.StoredSuggestion) error {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "review_suggestion", map[string]interface{}{"suggestion_id": s.ID})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).Suggestion.UpdateOneID(s.ID).
		Where(
			entsuggestion.TenantID(types.GetTenantID(ctx)),
			entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entsuggestion.Status(string(types.StatusPublished)),
			entsuggestion.ReviewStatus(types.SuggestionStatusPending),
		).
		SetReviewStatus(s.ReviewStatus).
		SetNillableReviewedBy(s.ReviewedBy).
		SetNillableReviewedAt(s.ReviewedAt).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if s.OverridePayload != nil {
		update = update.SetOverridePayload(s.OverridePayload)
	} else {
		update = update.ClearOverridePayload()
	}
	if _, err := update.Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("This reply was already triaged. Reload to see the decision.").
				WithReportableDetails(map[string]interface{}{"suggestion_id": s.ID}).
				Mark(ierr.ErrVersionConflict)
		}
		return dbError(err, "Failed to save the decision")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *suggestionRepository) SupersedeOlderPending(ctx context.Context, invoiceID string) error {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "supersede_older_pending_suggestions", map[string]interface{}{"invoice_id": invoiceID})
	defer FinishSpan(span)

	// Ordered by when each message was written, then recorded, as the thread orders them.
	_, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE suggestions s SET review_status = 'superseded', updated_at = $4
		FROM email_logs m
		WHERE s.tenant_id = $1 AND s.environment_id = $2 AND s.entity_type = 'invoice' AND s.entity_id = $3
		  AND s.status = 'published' AND s.suggestion_type = 'reply_triage' AND s.review_status = 'pending'
		  AND m.id = s.source_email_log_id AND m.tenant_id = $1 AND m.environment_id = $2
		  AND EXISTS (
		    SELECT 1 FROM suggestions o
		    JOIN email_logs om ON om.id = o.source_email_log_id AND om.tenant_id = $1 AND om.environment_id = $2
		    WHERE o.tenant_id = $1 AND o.environment_id = $2 AND o.entity_type = 'invoice' AND o.entity_id = $3
		      AND o.status = 'published' AND o.suggestion_type = 'reply_triage' AND o.review_status <> 'auto_applied'
		      AND o.id <> s.id AND (om.sent_at, om.created_at) > (m.sent_at, m.created_at))`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), invoiceID, clock.Now())
	if err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the invoice's suggestions")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *suggestionRepository) ListBySourceMessages(ctx context.Context, emailLogIDs []string) ([]*domainSuggestion.StoredSuggestion, error) {
	if len(emailLogIDs) == 0 {
		return nil, nil
	}
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "list_suggestions_by_source_messages", map[string]interface{}{"messages": len(emailLogIDs)})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).Suggestion.Query().
		Where(
			entsuggestion.TenantID(types.GetTenantID(ctx)),
			entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entsuggestion.Status(string(types.StatusPublished)),
			entsuggestion.SourceEmailLogIDIn(emailLogIDs...),
		).
		Order(ent.Asc(entsuggestion.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the suggestions")
	}
	out := make([]*domainSuggestion.StoredSuggestion, 0, len(rows))
	for _, row := range rows {
		out = append(out, storedSuggestionFromEnt(row))
	}
	SetSpanSuccess(span)
	return out, nil
}

// ReplyTriageStates reads the settled intent from the newest message of a thread still awaiting an answer, by when it
// was written; auto-replies and superseded readings never count.
func (r *suggestionRepository) ReplyTriageStates(ctx context.Context, invoiceIDs []string) (map[string]*domainSuggestion.ReplyTriageState, error) {
	states := map[string]*domainSuggestion.ReplyTriageState{}
	if len(invoiceIDs) == 0 {
		return states, nil
	}
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "reply_triage_states", map[string]interface{}{"invoices": len(invoiceIDs)})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, `
		SELECT s.entity_id,
		       (array_agg(coalesce(s.override_payload->>'intent', s.payload->>'intent') ORDER BY m.sent_at DESC, m.created_at DESC)
		          FILTER (WHERE t.awaiting_reply))[1],
		       bool_or(s.review_status = 'pending')
		FROM suggestions s
		JOIN email_logs m ON m.id = s.source_email_log_id AND m.tenant_id = s.tenant_id AND m.environment_id = s.environment_id
		  AND m.status = 'published'
		LEFT JOIN email_threads t ON t.id = m.email_thread_id AND t.tenant_id = s.tenant_id AND t.environment_id = s.environment_id
		WHERE s.tenant_id = $1 AND s.environment_id = $2 AND s.entity_type = 'invoice' AND s.entity_id = ANY($3::text[])
		  AND s.status = 'published' AND s.suggestion_type = 'reply_triage'
		  AND s.review_status NOT IN ('auto_applied', 'superseded')
		GROUP BY s.entity_id`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), pq.Array(invoiceIDs))
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the invoices' reply triage")
	}
	err = scanRows(rows, func() error {
		var invoiceID string
		var intent sql.NullString
		var pending sql.NullBool
		if err := rows.Scan(&invoiceID, &intent, &pending); err != nil {
			return err
		}
		states[invoiceID] = &domainSuggestion.ReplyTriageState{Intent: types.ReplyTriageIntent(intent.String), Pending: pending.Bool}
		return nil
	})
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the invoices' reply triage")
	}
	SetSpanSuccess(span)
	return states, nil
}

func suggestionError(err error, id string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).
			WithHint("Suggestion not found").
			WithReportableDetails(map[string]interface{}{"suggestion_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).
		WithHint("Failed to read the suggestion").
		WithReportableDetails(map[string]interface{}{"suggestion_id": id}).
		Mark(ierr.ErrDatabase)
}

func storedSuggestionFromEnt(e *ent.Suggestion) *domainSuggestion.StoredSuggestion {
	s := &domainSuggestion.StoredSuggestion{
		ID:               e.ID,
		EnvironmentID:    e.EnvironmentID,
		EntityType:       e.EntityType,
		EntityID:         e.EntityID,
		SourceEmailLogID: e.SourceEmailLogID,
		SuggestionType:   e.SuggestionType,
		Source:           e.Source,
		Confidence:       e.Confidence,
		Evidence:         e.Evidence,
		ReviewStatus:     e.ReviewStatus,
		OverridePayload:  e.OverridePayload,
		ReviewedBy:       e.ReviewedBy,
		ReviewedAt:       e.ReviewedAt,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
	if e.Payload != nil {
		s.Payload = *e.Payload
	}
	return s
}
