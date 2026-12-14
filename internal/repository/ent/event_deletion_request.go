package ent

import (
	"context"
	"sort"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/ent"
	entDeletion "github.com/flexprice/flexprice/ent/eventdeletionrequest"
	"github.com/flexprice/flexprice/ent/predicate"
	domainEvents "github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type eventDeletionRequestRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewEventDeletionRequestRepository(client postgres.IClient, log *logger.Logger) domainEvents.DeletionRequestRepository {
	return &eventDeletionRequestRepository{client: client, log: log}
}

func (r *eventDeletionRequestRepository) CreateBulk(ctx context.Context, requests []*domainEvents.DeletionRequest) error {
	if len(requests) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "event_deletion_request", "create_bulk", map[string]interface{}{
		"request_id": requests[0].RequestID,
		"count":      len(requests),
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	builders := make([]*ent.EventDeletionRequestCreate, len(requests))
	for i, req := range requests {
		if err := req.Validate(); err != nil {
			return err
		}
		if req.EnvironmentID == "" {
			req.EnvironmentID = types.GetEnvironmentID(ctx)
		}
		builders[i] = client.EventDeletionRequest.Create().
			SetID(req.ID).
			SetTenantID(types.GetTenantID(ctx)).
			SetEnvironmentID(req.EnvironmentID).
			SetRequestID(req.RequestID).
			SetExternalCustomerID(req.ExternalCustomerID).
			SetPeriodStart(req.PeriodStart).
			SetPeriodEnd(req.PeriodEnd).
			SetDeletionStatus(req.DeletionStatus).
			SetStartedAt(req.StartedAt).
			SetNillableCompletedAt(req.CompletedAt).
			SetNillableFailedAt(req.FailedAt).
			SetNillableFailureReason(req.FailureReason).
			SetSkipPayload(req.SkipPayload).
			SetNillableStep(lo.EmptyableToPtr(req.Step)).
			SetScope(&types.EventDeletionScope{
				ExternalCustomerIDs: req.ExternalCustomerIDs,
				FeatureIDs:          req.FeatureIDs,
				EventIDs:            req.EventIDs,
			}).
			SetStatus(string(types.StatusPublished)).
			SetCreatedBy(types.GetUserID(ctx)).
			SetUpdatedBy(types.GetUserID(ctx))
	}

	if _, err := client.EventDeletionRequest.CreateBulk(builders...).Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("A deletion is already in progress for one of the customers in this request").
				WithReportableDetails(map[string]interface{}{
					"reason": types.EventDeletionReasonDeletionInProgress,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create the event deletion request").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *eventDeletionRequestRepository) ListAll(
	ctx context.Context,
	filter *types.EventDeletionRequestFilter,
) ([]*domainEvents.DeletionRequest, error) {
	if filter == nil {
		filter = types.NewNoLimitEventDeletionRequestFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	span := StartRepositorySpan(ctx, "event_deletion_request", "list_all", map[string]interface{}{
		"customer_count":  len(filter.ExternalCustomerIDs),
		"deletion_status": filter.DeletionStatus,
	})
	defer FinishSpan(span)

	query := r.client.Reader(ctx).EventDeletionRequest.Query().
		Where(
			entDeletion.TenantID(types.GetTenantID(ctx)),
			entDeletion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entDeletion.Status(string(types.StatusPublished)),
		)
	query = r.applyFilters(query, filter)

	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list the event deletion requests").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainEvents.DeletionRequestListFromEnt(rows), nil
}

func (r *eventDeletionRequestRepository) applyFilters(
	query *ent.EventDeletionRequestQuery,
	filter *types.EventDeletionRequestFilter,
) *ent.EventDeletionRequestQuery {
	if len(filter.ExternalCustomerIDs) > 0 {
		query = query.Where(entDeletion.ExternalCustomerIDIn(filter.ExternalCustomerIDs...))
	}
	if filter.DeletionStatus != "" {
		query = query.Where(entDeletion.DeletionStatus(filter.DeletionStatus))
	}
	if filter.PeriodStartLT != nil {
		query = query.Where(entDeletion.PeriodStartLT(*filter.PeriodStartLT))
	}
	if filter.PeriodEndGT != nil {
		query = query.Where(entDeletion.PeriodEndGT(*filter.PeriodEndGT))
	}
	if filter.StartedAtLT != nil {
		query = query.Where(entDeletion.StartedAtLT(*filter.StartedAtLT))
	}
	if filter.CompletedAtLT != nil {
		query = query.Where(entDeletion.CompletedAtLT(*filter.CompletedAtLT))
	}
	if filter.HasLastError != nil {
		if *filter.HasLastError {
			query = query.Where(entDeletion.LastErrorNotNil())
		} else {
			query = query.Where(entDeletion.LastErrorIsNil())
		}
	}
	if filter.Rechecked != nil {
		if *filter.Rechecked {
			query = query.Where(entDeletion.RecheckNotNil())
		} else {
			query = query.Where(entDeletion.RecheckIsNil())
		}
	}
	return query
}

func (r *eventDeletionRequestRepository) MarkTerminal(
	ctx context.Context,
	ids []string,
	status types.EventDeletionStatus,
	reason types.EventDeletionFailureReason,
) error {
	if len(ids) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "event_deletion_request", "mark_terminal", map[string]interface{}{
		"row_count":       len(ids),
		"deletion_status": status,
	})
	defer FinishSpan(span)

	now := clock.Now()
	update := r.client.Writer(ctx).EventDeletionRequest.Update().
		Where(
			entDeletion.TenantID(types.GetTenantID(ctx)),
			entDeletion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entDeletion.IDIn(ids...),
			entDeletion.DeletionStatus(types.EventDeletionStatusDeleting),
		).
		SetDeletionStatus(status).
		SetUpdatedBy(types.GetUserID(ctx))

	if status == types.EventDeletionStatusCompleted {
		update = update.SetCompletedAt(now).ClearLastError()
	} else {
		update = update.SetFailedAt(now).SetFailureReason(reason.String())
	}

	if _, err := update.SaveReturning(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to close the event deletion request").
			WithReportableDetails(map[string]interface{}{"ids": ids}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *eventDeletionRequestRepository) ListByRequestID(
	ctx context.Context,
	requestID string,
) ([]*domainEvents.DeletionRequest, error) {
	rows, err := r.client.Writer(ctx).EventDeletionRequest.Query().
		Where(
			entDeletion.TenantID(types.GetTenantID(ctx)),
			entDeletion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entDeletion.Status(string(types.StatusPublished)),
			entDeletion.RequestID(requestID),
		).
		All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list the event deletion request rows").
			Mark(ierr.ErrDatabase)
	}

	return domainEvents.DeletionRequestListFromEnt(rows), nil
}

func (r *eventDeletionRequestRepository) ListRequests(
	ctx context.Context,
	filter *types.EventDeletionRequestFilter,
) ([]*domainEvents.DeletionRequest, int, error) {
	if filter == nil {
		filter = types.NewNoLimitEventDeletionRequestFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, 0, err
	}

	span := StartRepositorySpan(ctx, "event_deletion_request", "list_requests", map[string]interface{}{
		"deletion_status": filter.DeletionStatus,
	})
	defer FinishSpan(span)

	scope := []predicate.EventDeletionRequest{
		entDeletion.TenantID(types.GetTenantID(ctx)),
		entDeletion.EnvironmentID(types.GetEnvironmentID(ctx)),
		entDeletion.Status(string(types.StatusPublished)),
	}
	idScope := append(append([]predicate.EventDeletionRequest{}, scope...), requestFilterPredicates(filter)...)

	var requestIDs []string
	err := r.client.Reader(ctx).EventDeletionRequest.Query().
		Where(idScope...).
		Order(func(s *sql.Selector) {
			s.OrderBy(
				sql.Desc(sql.Min(s.C(entDeletion.FieldStartedAt))),
				sql.Desc(s.C(entDeletion.FieldRequestID)),
			)
		}).
		GroupBy(entDeletion.FieldRequestID).
		Scan(ctx, &requestIDs)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to list the event deletion requests").
			Mark(ierr.ErrDatabase)
	}

	total := len(requestIDs)
	pageIDs := paginateIDs(requestIDs, filter.GetOffset(), filter.GetLimit(), filter.QueryFilter == nil || filter.IsUnlimited())
	if len(pageIDs) == 0 {
		SetSpanSuccess(span)
		return nil, total, nil
	}

	rows, err := r.client.Reader(ctx).EventDeletionRequest.Query().
		Where(append(scope, entDeletion.RequestIDIn(pageIDs...))...).
		Order(ent.Asc(entDeletion.FieldCreatedAt), ent.Asc(entDeletion.FieldID)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to list the event deletion request rows").
			Mark(ierr.ErrDatabase)
	}

	position := make(map[string]int, len(pageIDs))
	for i, id := range pageIDs {
		position[id] = i
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return position[rows[i].RequestID] < position[rows[j].RequestID]
	})

	SetSpanSuccess(span)
	return domainEvents.DeletionRequestListFromEnt(rows), total, nil
}

func requestFilterPredicates(filter *types.EventDeletionRequestFilter) []predicate.EventDeletionRequest {
	var predicates []predicate.EventDeletionRequest

	if filter.DeletionStatus != "" {
		predicates = append(predicates, entDeletion.DeletionStatus(filter.DeletionStatus))
	}

	if filter.ExternalCustomerID != "" {
		predicates = append(predicates, predicate.EventDeletionRequest(func(s *sql.Selector) {
			s.Where(sql.Or(
				sql.EQ(s.C(entDeletion.FieldExternalCustomerID), filter.ExternalCustomerID),
				sqljson.ValueContains(entDeletion.FieldScope, filter.ExternalCustomerID, sqljson.Path("external_customer_ids")),
			))
		}))
	}

	if len(filter.FeatureIDs) > 0 {
		predicates = append(predicates, predicate.EventDeletionRequest(func(s *sql.Selector) {
			matches := make([]*sql.Predicate, 0, len(filter.FeatureIDs))
			for _, featureID := range filter.FeatureIDs {
				matches = append(matches, sqljson.ValueContains(entDeletion.FieldScope, featureID, sqljson.Path("feature_ids")))
			}
			s.Where(sql.Or(matches...))
		}))
	}

	if filter.StartTime != nil {
		predicates = append(predicates, entDeletion.StartedAtGTE(*filter.StartTime))
	}
	if filter.EndTime != nil {
		predicates = append(predicates, entDeletion.StartedAtLT(*filter.EndTime))
	}

	return predicates
}

func paginateIDs(ids []string, offset, limit int, unlimited bool) []string {
	if offset >= len(ids) {
		return nil
	}
	ids = ids[offset:]
	if unlimited || limit >= len(ids) {
		return ids
	}
	return ids[:limit]
}

func (r *eventDeletionRequestRepository) UpdateProgress(
	ctx context.Context,
	requestID string,
	progress *domainEvents.DeletionProgress,
) error {
	update := r.client.Writer(ctx).EventDeletionRequest.Update().
		Where(
			entDeletion.TenantID(types.GetTenantID(ctx)),
			entDeletion.EnvironmentID(types.GetEnvironmentID(ctx)),
			entDeletion.Status(string(types.StatusPublished)),
			entDeletion.RequestID(requestID),
		).
		SetUpdatedBy(types.GetUserID(ctx))

	if progress.Step != nil {
		update = update.SetStep(*progress.Step)
	}
	if progress.ManifestRows != nil {
		update = update.SetManifestRows(*progress.ManifestRows)
	}
	if progress.ManifestEvents != nil {
		update = update.SetManifestEvents(*progress.ManifestEvents)
	}
	if progress.DeletedMeterUsageRows != nil {
		update = update.SetDeletedMeterUsageRows(*progress.DeletedMeterUsageRows)
	}
	if progress.MutationAttempts != nil {
		update = update.SetMutationAttempts(progress.MutationAttempts)
	}
	if progress.Recheck != nil {
		update = update.SetRecheck(progress.Recheck)
	}
	if progress.LastError != nil {
		update = update.SetLastError(*progress.LastError)
	}
	if progress.ClearLastError {
		update = update.ClearLastError()
	}

	if _, err := update.Save(ctx); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to update the event deletion progress").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrDatabase)
	}

	return nil
}
