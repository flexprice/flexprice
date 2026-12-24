package ent

import (
	"context"
	"errors"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	entcommitment "github.com/flexprice/flexprice/ent/commitment"
	"github.com/flexprice/flexprice/ent/predicate"
	entSchema "github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	domain "github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type commitmentRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewCommitmentRepository(client postgres.IClient, log *logger.Logger) domain.Repository {
	return &commitmentRepository{
		client: client,
		log:    log,
	}
}

func (r *commitmentRepository) scoped(ctx context.Context) *ent.CommitmentQuery {
	return r.client.Reader(ctx).Commitment.Query().
		Where(
			entcommitment.TenantID(types.GetTenantID(ctx)),
			entcommitment.EnvironmentID(types.GetEnvironmentID(ctx)),
			entcommitment.Status(string(types.StatusPublished)),
		)
}

func (r *commitmentRepository) Create(ctx context.Context, c *domain.Commitment) (*domain.Commitment, error) {
	span := StartRepositorySpan(ctx, "commitment", "create", map[string]interface{}{
		"commitment_id": c.ID,
	})
	defer FinishSpan(span)

	if c.EnvironmentID == "" {
		c.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	create := r.client.Writer(ctx).Commitment.Create().
		SetID(c.ID).
		SetSubscriptionID(c.SubscriptionID).
		SetCustomerID(c.CustomerID).
		SetNillableProductID(c.ProductID).
		SetName(c.Name).
		SetInvoiceLabel(c.InvoiceLabel).
		SetNillableInvoiceDescription(c.InvoiceDescription).
		SetCurrency(c.Currency).
		SetScopeEntityType(c.ScopeEntityType).
		SetScopeEntityID(c.ScopeEntityID).
		SetType(c.Type).
		SetValue(c.Value).
		SetNillableCommittedPriceID(c.CommittedPriceID).
		SetNillableOveragePriceID(c.OveragePriceID).
		SetMeasurement(c.Measurement).
		SetActiveWindows(c.ActiveWindows).
		// Active windows are UTC; the column stays until a migration drops it.
		SetTimezone(types.DefaultTimezone).
		SetPriority(c.Priority).
		SetBinding(c.Binding).
		SetNillableCollectionMethod(c.CollectionMethod).
		SetNillableTotalAmount(c.TotalAmount).
		SetNillableInstalmentInvoicing(c.InstalmentInvoicing).
		SetStartDate(c.StartDate).
		SetNillableEndDate(c.EndDate).
		SetNillableOnEarlyTermination(c.OnEarlyTermination).
		SetNillableIdempotencyKey(c.IdempotencyKey).
		SetMetadata(c.Metadata).
		SetTenantID(c.TenantID).
		SetEnvironmentID(c.EnvironmentID).
		SetStatus(string(c.Status)).
		SetCreatedAt(c.CreatedAt).
		SetUpdatedAt(c.UpdatedAt).
		SetCreatedBy(c.CreatedBy).
		SetUpdatedBy(c.UpdatedBy)

	if c.CommitmentStatus != "" {
		create = create.SetCommitmentStatus(c.CommitmentStatus)
	}

	created, err := create.Save(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsConstraintError(err) {
			var pqErr *pq.Error
			if c.IdempotencyKey != nil && errors.As(err, &pqErr) && pqErr.Constraint == entSchema.CommitmentIdempotencyKeyConstraint {
				return nil, ierr.WithError(err).
					WithHint("A commitment with this idempotency key already exists").
					Mark(ierr.ErrAlreadyExists)
			}

			return nil, ierr.WithError(err).
				WithHint("Commitment violates a database constraint").
				Mark(ierr.ErrDatabase)
		}

		return nil, ierr.WithError(err).
			WithHint("Failed to create commitment").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domain.FromEnt(created), nil
}

func (r *commitmentRepository) Get(ctx context.Context, id string) (*domain.Commitment, error) {
	span := StartRepositorySpan(ctx, "commitment", "get", map[string]interface{}{
		"commitment_id": id,
	})
	defer FinishSpan(span)

	row, err := r.scoped(ctx).
		Where(entcommitment.ID(id)).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Commitment %s not found", id).
				Mark(ierr.ErrNotFound)
		}

		return nil, ierr.WithError(err).
			WithHint("Failed to get commitment").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domain.FromEnt(row), nil
}

func (r *commitmentRepository) GetByIdempotencyKey(ctx context.Context, key string) (*domain.Commitment, error) {
	span := StartRepositorySpan(ctx, "commitment", "get_by_idempotency_key", map[string]interface{}{
		"idempotency_key": key,
	})
	defer FinishSpan(span)

	row, err := r.scoped(ctx).
		Where(entcommitment.IdempotencyKey(key)).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Commitment not found").
				Mark(ierr.ErrNotFound)
		}

		return nil, ierr.WithError(err).
			WithHint("Failed to get commitment").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domain.FromEnt(row), nil
}

// Update persists only the fields that may change after creation.
func (r *commitmentRepository) Update(ctx context.Context, c *domain.Commitment) (*domain.Commitment, error) {
	span := StartRepositorySpan(ctx, "commitment", "update", map[string]interface{}{
		"commitment_id": c.ID,
	})
	defer FinishSpan(span)

	upd := r.client.Writer(ctx).Commitment.UpdateOneID(c.ID).
		Where(
			entcommitment.TenantID(types.GetTenantID(ctx)),
			entcommitment.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetName(c.Name).
		SetInvoiceLabel(c.InvoiceLabel).
		SetMetadata(c.Metadata).
		SetNillableProductID(c.ProductID).
		SetNillableTerminatedAt(c.TerminatedAt).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))

	if c.CommitmentStatus != "" {
		upd = upd.SetCommitmentStatus(c.CommitmentStatus)
	}

	if c.InvoiceDescription != nil {
		upd = upd.SetInvoiceDescription(*c.InvoiceDescription)
	} else {
		upd = upd.ClearInvoiceDescription()
	}

	row, err := upd.Save(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Commitment %s not found", c.ID).
				Mark(ierr.ErrNotFound)
		}

		return nil, ierr.WithError(err).
			WithHint("Failed to update commitment").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domain.FromEnt(row), nil
}

func (r *commitmentRepository) Delete(ctx context.Context, id string) error {
	span := StartRepositorySpan(ctx, "commitment", "delete", map[string]interface{}{
		"commitment_id": id,
	})
	defer FinishSpan(span)

	_, err := r.client.Writer(ctx).Commitment.UpdateOneID(id).
		Where(
			entcommitment.TenantID(types.GetTenantID(ctx)),
			entcommitment.EnvironmentID(types.GetEnvironmentID(ctx)),
			entcommitment.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Commitment %s not found", id).
				Mark(ierr.ErrNotFound)
		}

		return ierr.WithError(err).
			WithHint("Failed to delete commitment").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *commitmentRepository) List(ctx context.Context, filter *domain.Filter) ([]*domain.Commitment, error) {
	if filter == nil {
		filter = domain.NewNoLimitFilter()
	}

	span := StartRepositorySpan(ctx, "commitment", "list", map[string]interface{}{
		"limit":  filter.GetLimit(),
		"offset": filter.GetOffset(),
	})
	defer FinishSpan(span)

	if err := filter.Validate(); err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	q, err := applyCommitmentFilter(ctx, r.scoped(ctx), filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	q, err = applyCommitmentSort(q, filter.Sort)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	if !filter.IsUnlimited() {
		q = q.Limit(filter.GetLimit()).Offset(filter.GetOffset())
	}

	rows, err := q.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list commitments").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domain.FromEntList(rows), nil
}

func (r *commitmentRepository) ListTrueUpCustomerIDs(ctx context.Context, start, end time.Time) ([]string, error) {
	span := StartRepositorySpan(ctx, "commitment", "list_true_up_customer_ids", map[string]interface{}{
		"tenant_id":      types.GetTenantID(ctx),
		"environment_id": types.GetEnvironmentID(ctx),
	})
	defer FinishSpan(span)

	ids, err := r.scoped(ctx).
		Where(
			entcommitment.Binding(true),
			entcommitment.CollectionMethod(types.CommitmentCollectionPerPeriod),
			entcommitment.CommitmentStatusIn(types.CommitmentStatusActive, types.CommitmentStatusTerminated),
			entcommitment.StartDateLT(end),
			entcommitment.Or(entcommitment.EndDateIsNil(), entcommitment.EndDateGT(start)),
			entcommitment.Or(
				entcommitment.TerminatedAtIsNil(),
				entcommitment.And(
					entcommitment.TerminatedAtGT(start),
					sql.FieldsGT(entcommitment.FieldTerminatedAt, entcommitment.FieldStartDate),
				),
			),
		).
		GroupBy(entcommitment.FieldCustomerID).
		Strings(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers with commitment true-ups").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return ids, nil
}

func (r *commitmentRepository) Count(ctx context.Context, filter *domain.Filter) (int, error) {
	if filter == nil {
		filter = domain.NewNoLimitFilter()
	}

	if err := filter.Validate(); err != nil {
		return 0, err
	}

	span := StartRepositorySpan(ctx, "commitment", "count", map[string]interface{}{})
	defer FinishSpan(span)

	q, err := applyCommitmentFilter(ctx, r.scoped(ctx), filter)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	n, err := q.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count commitments").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return n, nil
}

func (r *commitmentRepository) CountBy(ctx context.Context, filter *domain.Filter, column string) (map[string]int, error) {
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	span := StartRepositorySpan(ctx, "commitment", "count_by", map[string]interface{}{
		"column": column,
	})
	defer FinishSpan(span)

	if !entcommitment.ValidColumn(column) {
		return nil, ierr.NewErrorf("unknown column '%s' in commitment count", column).
			Mark(ierr.ErrValidation)
	}

	q, err := applyCommitmentFilter(ctx, r.scoped(ctx), filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	var rows []struct {
		Value *string `json:"value"`
		Count int     `json:"count"`
	}
	groupByColumn := func(s *sql.Selector) string {
		s.GroupBy(s.C(column))
		return sql.As(s.C(column), "value")
	}
	if err := q.Aggregate(groupByColumn, ent.As(ent.Count(), "count")).Scan(ctx, &rows); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to count commitments").
			Mark(ierr.ErrDatabase)
	}

	countByValue := make(map[string]int, len(rows))
	for _, row := range rows {
		if row.Value != nil && *row.Value != "" {
			countByValue[*row.Value] = row.Count
		}
	}

	SetSpanSuccess(span)
	return countByValue, nil
}

func applyCommitmentFilter(ctx context.Context, q *ent.CommitmentQuery, f *domain.Filter) (*ent.CommitmentQuery, error) {
	preds := []predicate.Commitment{}
	if len(f.IDs) > 0 {
		preds = append(preds, entcommitment.IDIn(f.IDs...))
	}

	if len(f.SubscriptionIDs) > 0 {
		preds = append(preds, entcommitment.SubscriptionIDIn(f.SubscriptionIDs...))
	}

	if len(f.CustomerIDs) > 0 {
		preds = append(preds, entcommitment.CustomerIDIn(f.CustomerIDs...))
	}

	if len(f.Statuses) > 0 {
		preds = append(preds, entcommitment.CommitmentStatusIn(f.Statuses...))
	}

	if f.ScopeType != nil {
		preds = append(preds, entcommitment.ScopeEntityTypeEQ(*f.ScopeType))
	}

	if len(f.ScopeIDs) > 0 {
		preds = append(preds, entcommitment.ScopeEntityIDIn(f.ScopeIDs...))
	}

	if len(f.ProductIDs) > 0 {
		preds = append(preds, entcommitment.ProductIDIn(f.ProductIDs...))
	}

	if f.NoProduct {
		preds = append(preds, entcommitment.ProductIDIsNil())
	}

	if f.ExcludeContractCharges {
		preds = append(preds, func(s *sql.Selector) {
			s.Where(sql.NotIn(s.C(entcommitment.FieldSubscriptionID), contractSubscriptionIDs(ctx)))
		})
	}

	if f.ActiveFrom != nil {
		preds = append(preds, entcommitment.Or(entcommitment.EndDateIsNil(), entcommitment.EndDateGT(*f.ActiveFrom)))
	}

	if f.ActiveTo != nil {
		preds = append(preds, entcommitment.StartDateLT(*f.ActiveTo))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			preds = append(preds, entcommitment.CreatedAtGTE(*f.StartTime))
		}

		if f.EndTime != nil {
			preds = append(preds, entcommitment.CreatedAtLTE(*f.EndTime))
		}
	}

	if len(preds) > 0 {
		q = q.Where(preds...)
	}

	return dsl.ApplyFilters[*ent.CommitmentQuery, predicate.Commitment](
		q,
		f.Filters,
		resolveCommitmentField,
		func(p dsl.Predicate) predicate.Commitment { return predicate.Commitment(p) },
	)
}

// applyCommitmentSort orders by the requested fields, else by priority, start date and id.
func applyCommitmentSort(q *ent.CommitmentQuery, sort []*types.SortCondition) (*ent.CommitmentQuery, error) {
	if len(sort) == 0 {
		return q.Order(
			ent.Asc(entcommitment.FieldPriority),
			ent.Asc(entcommitment.FieldStartDate),
			ent.Asc(entcommitment.FieldID),
		), nil
	}

	return dsl.ApplySorts[*ent.CommitmentQuery, entcommitment.OrderOption](
		q,
		sort,
		resolveCommitmentField,
		func(o dsl.OrderFunc) entcommitment.OrderOption { return entcommitment.OrderOption(o) },
	)
}

func resolveCommitmentField(field string) (string, error) {
	if !entcommitment.ValidColumn(field) {
		return "", ierr.NewErrorf("unknown field name '%s' in commitment query", field).
			Mark(ierr.ErrValidation)
	}

	return field, nil
}
