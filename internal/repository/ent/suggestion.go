package ent

import (
	"context"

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
	client    postgres.IClient
	log       *logger.Logger
	queryOpts SuggestionQueryOptions
}

func NewSuggestionRepository(client postgres.IClient, log *logger.Logger) domainSuggestion.Repository {
	return &suggestionRepository{client: client, log: log, queryOpts: SuggestionQueryOptions{}}
}

func (r *suggestionRepository) Create(ctx context.Context, s *domainSuggestion.StoredSuggestion) error {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "create_suggestion", map[string]interface{}{"suggestion_id": s.ID})
	defer FinishSpan(span)

	if s.EnvironmentID == "" {
		s.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	payload := s.Payload
	c := r.client.Writer(ctx).Suggestion.Create().
		SetID(s.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(s.EnvironmentID).
		SetStatus(string(types.StatusPublished)).
		SetEntityType(s.EntityType).
		SetEntityID(s.EntityID).
		SetNillableSourceEmailLogID(s.SourceEmailLogID).
		SetSuggestionType(s.SuggestionType).
		SetSource(s.Source).
		SetConfidence(s.Confidence).
		SetPayload(&payload).
		SetReviewStatus(s.ReviewStatus).
		SetNillableReviewedBy(s.ReviewedBy).
		SetNillableReviewedAt(s.ReviewedAt).
		SetCreatedAt(s.CreatedAt).
		SetUpdatedAt(s.UpdatedAt).
		SetCreatedBy(s.CreatedBy).
		SetUpdatedBy(s.UpdatedBy)
	// Set only when present, so a missing one is SQL NULL rather than JSON null.
	if s.Evidence != nil {
		c.SetEvidence(s.Evidence)
	}
	if s.OverridePayload != nil {
		c.SetOverridePayload(s.OverridePayload)
	}
	if _, err := c.Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("This message already has a suggestion of this type").
				WithReportableDetails(map[string]interface{}{"source_email_log_id": s.SourceEmailLogID}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).WithHint("Failed to save the suggestion").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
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
	// Raw only for the row lock: ent here is generated without the sql/lock feature.
	rows, err := client.QueryContext(ctx,
		`SELECT id FROM suggestions WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the suggestion").Mark(ierr.ErrDatabase)
	}
	found, err := drainRows(rows)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the suggestion").Mark(ierr.ErrDatabase)
	}
	if !found {
		return nil, ierr.NewError("suggestion not found").WithHint("Suggestion not found").
			WithReportableDetails(map[string]interface{}{"suggestion_id": id}).Mark(ierr.ErrNotFound)
	}
	row, err := client.Suggestion.Query().
		Where(
			entsuggestion.ID(id),
			entsuggestion.TenantID(types.GetTenantID(ctx)),
			entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, suggestionError(err, id)
	}
	SetSpanSuccess(span)
	return storedSuggestionFromEnt(row), nil
}

func (r *suggestionRepository) Update(ctx context.Context, s *domainSuggestion.StoredSuggestion) error {
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "update_suggestion", map[string]interface{}{"suggestion_id": s.ID})
	defer FinishSpan(span)

	u := r.client.Writer(ctx).Suggestion.UpdateOneID(s.ID).
		Where(
			entsuggestion.TenantID(types.GetTenantID(ctx)),
			entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetReviewStatus(s.ReviewStatus).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if s.Status != "" {
		u.SetStatus(string(s.Status))
	}
	setOrClearField(s.OverridePayload, func(p types.ReplyTriagePayload) *ent.SuggestionUpdateOne { return u.SetOverridePayload(&p) },
		u.ClearOverridePayload)
	setOrClearField(s.ReviewedBy, u.SetReviewedBy, u.ClearReviewedBy)
	setOrClearField(s.ReviewedAt, u.SetReviewedAt, u.ClearReviewedAt)
	if _, err := u.Save(ctx); err != nil {
		SetSpanError(span, err)
		return suggestionError(err, s.ID)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *suggestionRepository) List(ctx context.Context, filter *types.SuggestionFilter) ([]*domainSuggestion.StoredSuggestion, error) {
	if filter == nil {
		filter = types.NewSuggestionFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "list_suggestions", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).Suggestion.Query())
	query = ApplySorting(query, filter, r.queryOpts)
	query = ApplyPagination(query, filter, r.queryOpts)
	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list suggestions").Mark(ierr.ErrDatabase)
	}
	out := make([]*domainSuggestion.StoredSuggestion, 0, len(rows))
	for _, row := range rows {
		out = append(out, storedSuggestionFromEnt(row))
	}
	SetSpanSuccess(span)
	return out, nil
}

func (r *suggestionRepository) Count(ctx context.Context, filter *types.SuggestionFilter) (int, error) {
	if filter == nil {
		filter = types.NewSuggestionFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "suggestion", "count_suggestions", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	count, err := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).Suggestion.Query()).Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to count suggestions").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return count, nil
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

type SuggestionQuery = *ent.SuggestionQuery

// SuggestionQueryOptions implements query options for suggestion filtering and sorting.
type SuggestionQueryOptions struct{}

func (o SuggestionQueryOptions) ApplyTenantFilter(ctx context.Context, query SuggestionQuery) SuggestionQuery {
	return query.Where(entsuggestion.TenantID(types.GetTenantID(ctx)))
}

func (o SuggestionQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query SuggestionQuery) SuggestionQuery {
	return query.Where(entsuggestion.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o SuggestionQueryOptions) ApplyStatusFilter(query SuggestionQuery, status string) SuggestionQuery {
	if status == "" {
		return query.Where(entsuggestion.Status(string(types.StatusPublished)))
	}
	return query.Where(entsuggestion.Status(status))
}

func (o SuggestionQueryOptions) ApplySortFilter(query SuggestionQuery, field string, order string) SuggestionQuery {
	field = o.GetFieldName(field)
	if field == "" {
		field = entsuggestion.FieldCreatedAt
	}
	if order == types.OrderAsc {
		return query.Order(ent.Asc(field), ent.Asc(entsuggestion.FieldID))
	}
	return query.Order(ent.Desc(field), ent.Desc(entsuggestion.FieldID))
}

func (o SuggestionQueryOptions) ApplyPaginationFilter(query SuggestionQuery, limit int, offset int) SuggestionQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o SuggestionQueryOptions) GetFieldName(field string) string {
	if entsuggestion.ValidColumn(field) {
		return field
	}
	return ""
}

func (o SuggestionQueryOptions) applyFilter(ctx context.Context, f *types.SuggestionFilter, query SuggestionQuery) SuggestionQuery {
	query = o.ApplyEnvironmentFilter(ctx, o.ApplyTenantFilter(ctx, query))
	query = o.ApplyStatusFilter(query, f.GetStatus())
	if f.EntityType != "" {
		query = query.Where(entsuggestion.EntityType(f.EntityType))
	}
	if len(f.EntityIDs) > 0 {
		query = query.Where(entsuggestion.EntityIDIn(f.EntityIDs...))
	}
	if len(f.SourceEmailLogIDs) > 0 {
		query = query.Where(entsuggestion.SourceEmailLogIDIn(f.SourceEmailLogIDs...))
	}
	if len(f.SuggestionTypes) > 0 {
		query = query.Where(entsuggestion.SuggestionTypeIn(f.SuggestionTypes...))
	}
	if len(f.ReviewStatuses) > 0 {
		query = query.Where(entsuggestion.ReviewStatusIn(f.ReviewStatuses...))
	}
	return query
}
