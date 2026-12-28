package ent

import (
	"context"

	"github.com/flexprice/flexprice/ent"
	entpromise "github.com/flexprice/flexprice/ent/promise"
	"github.com/flexprice/flexprice/internal/clock"
	domainPromise "github.com/flexprice/flexprice/internal/domain/promise"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type promiseRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts PromiseQueryOptions
}

func NewPromiseRepository(client postgres.IClient, log *logger.Logger) domainPromise.Repository {
	return &promiseRepository{client: client, log: log, queryOpts: PromiseQueryOptions{}}
}

func (r *promiseRepository) Create(ctx context.Context, p *domainPromise.Promise) error {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "create_promise", map[string]interface{}{"promise_id": p.ID})
	defer FinishSpan(span)

	if p.EnvironmentID == "" {
		p.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	_, err := r.client.Writer(ctx).Promise.Create().
		SetID(p.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(p.EnvironmentID).
		SetStatus(string(types.StatusPublished)).
		SetInvoiceID(p.InvoiceID).
		SetCustomerID(p.CustomerID).
		SetNillableSourceEmailLogID(p.SourceEmailLogID).
		SetNillableTrancheGroupID(p.TrancheGroupID).
		SetTrancheIndex(p.TrancheIndex).
		SetPromisedAmount(p.PromisedAmount).
		SetCurrency(p.Currency).
		SetNillablePromisedDate(p.PromisedDate).
		SetGraceDays(p.GraceDays).
		SetNillableGraceUntil(p.GraceUntil).
		SetState(p.State).
		SetNillableNote(p.Note).
		SetNillableResolvedAt(p.ResolvedAt).
		SetNillableResolvedReason(p.ResolvedReason).
		SetCreatedAt(p.CreatedAt).
		SetUpdatedAt(p.UpdatedAt).
		SetCreatedBy(p.CreatedBy).
		SetUpdatedBy(p.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).WithHint("This promise was already recorded").
				WithReportableDetails(map[string]interface{}{"promise_id": p.ID}).Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).WithHint("Failed to save the promise").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *promiseRepository) Get(ctx context.Context, id string) (*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "get_promise", map[string]interface{}{"promise_id": id})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).Promise.Query().
		Where(
			entpromise.ID(id),
			entpromise.TenantID(types.GetTenantID(ctx)),
			entpromise.EnvironmentID(types.GetEnvironmentID(ctx)),
			entpromise.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, promiseError(err, id)
	}
	SetSpanSuccess(span)
	return domainPromise.FromEnt(row), nil
}

func (r *promiseRepository) GetForUpdate(ctx context.Context, id string) (*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "get_promise_for_update", map[string]interface{}{"promise_id": id})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	// Raw only for the row lock: ent here is generated without the sql/lock feature.
	rows, err := client.QueryContext(ctx,
		`SELECT id FROM promises WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the promise").Mark(ierr.ErrDatabase)
	}
	found, err := drainRows(rows)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the promise").Mark(ierr.ErrDatabase)
	}
	if !found {
		return nil, ierr.NewError("promise not found").WithHint("Promise not found").
			WithReportableDetails(map[string]interface{}{"promise_id": id}).Mark(ierr.ErrNotFound)
	}
	row, err := client.Promise.Query().
		Where(
			entpromise.ID(id),
			entpromise.TenantID(types.GetTenantID(ctx)),
			entpromise.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, promiseError(err, id)
	}
	SetSpanSuccess(span)
	return domainPromise.FromEnt(row), nil
}

func (r *promiseRepository) Update(ctx context.Context, p *domainPromise.Promise) error {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "update_promise", map[string]interface{}{"promise_id": p.ID})
	defer FinishSpan(span)

	u := r.client.Writer(ctx).Promise.UpdateOneID(p.ID).
		Where(
			entpromise.TenantID(types.GetTenantID(ctx)),
			entpromise.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetState(p.State).
		SetGraceDays(p.GraceDays).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if p.Status != "" {
		u.SetStatus(string(p.Status))
	}
	setOrClearField(p.PromisedDate, u.SetPromisedDate, u.ClearPromisedDate)
	setOrClearField(p.GraceUntil, u.SetGraceUntil, u.ClearGraceUntil)
	setOrClearField(p.Note, u.SetNote, u.ClearNote)
	setOrClearField(p.ResolvedAt, u.SetResolvedAt, u.ClearResolvedAt)
	setOrClearField(p.ResolvedReason, u.SetResolvedReason, u.ClearResolvedReason)
	if _, err := u.Save(ctx); err != nil {
		SetSpanError(span, err)
		return promiseError(err, p.ID)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *promiseRepository) List(ctx context.Context, filter *types.PromiseFilter) ([]*domainPromise.Promise, error) {
	if filter == nil {
		filter = types.NewPromiseFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "list_promises", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).Promise.Query())
	query = ApplySorting(query, filter, r.queryOpts)
	query = ApplyPagination(query, filter, r.queryOpts)
	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list promises").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainPromise.FromEntList(rows), nil
}

func (r *promiseRepository) Count(ctx context.Context, filter *types.PromiseFilter) (int, error) {
	if filter == nil {
		filter = types.NewPromiseFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "count_promises", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	count, err := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).Promise.Query()).Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to count promises").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return count, nil
}

func promiseError(err error, id string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).
			WithHint("Promise not found").
			WithReportableDetails(map[string]interface{}{"promise_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).
		WithHint("Failed to read the promise").
		WithReportableDetails(map[string]interface{}{"promise_id": id}).
		Mark(ierr.ErrDatabase)
}

type PromiseQuery = *ent.PromiseQuery

// PromiseQueryOptions implements query options for promise filtering and sorting.
type PromiseQueryOptions struct{}

func (o PromiseQueryOptions) ApplyTenantFilter(ctx context.Context, query PromiseQuery) PromiseQuery {
	return query.Where(entpromise.TenantID(types.GetTenantID(ctx)))
}

func (o PromiseQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query PromiseQuery) PromiseQuery {
	return query.Where(entpromise.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o PromiseQueryOptions) ApplyStatusFilter(query PromiseQuery, status string) PromiseQuery {
	if status == "" {
		return query.Where(entpromise.Status(string(types.StatusPublished)))
	}
	return query.Where(entpromise.Status(status))
}

func (o PromiseQueryOptions) ApplySortFilter(query PromiseQuery, field string, order string) PromiseQuery {
	field = o.GetFieldName(field)
	if field == "" {
		field = entpromise.FieldCreatedAt
	}
	if order == types.OrderAsc {
		return query.Order(ent.Asc(field), ent.Asc(entpromise.FieldTrancheIndex), ent.Asc(entpromise.FieldID))
	}
	return query.Order(ent.Desc(field), ent.Asc(entpromise.FieldTrancheIndex), ent.Desc(entpromise.FieldID))
}

func (o PromiseQueryOptions) ApplyPaginationFilter(query PromiseQuery, limit int, offset int) PromiseQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o PromiseQueryOptions) GetFieldName(field string) string {
	if entpromise.ValidColumn(field) {
		return field
	}
	return ""
}

// applyFilter scopes to the tenant and environment in ctx unless the filter reads across tenants, then applies the
// status and field filters.
func (o PromiseQueryOptions) applyFilter(ctx context.Context, f *types.PromiseFilter, query PromiseQuery) PromiseQuery {
	if !f.AcrossTenants {
		query = o.ApplyEnvironmentFilter(ctx, o.ApplyTenantFilter(ctx, query))
	}
	query = o.ApplyStatusFilter(query, f.GetStatus())
	if len(f.InvoiceIDs) > 0 {
		query = query.Where(entpromise.InvoiceIDIn(f.InvoiceIDs...))
	}
	if len(f.States) > 0 {
		query = query.Where(entpromise.StateIn(f.States...))
	}
	if f.GraceEndedBefore != nil {
		query = query.Where(entpromise.GraceUntilLT(*f.GraceEndedBefore))
	}
	return query
}
