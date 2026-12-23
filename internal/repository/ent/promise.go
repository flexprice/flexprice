package ent

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	entpromise "github.com/flexprice/flexprice/ent/promise"
	"github.com/flexprice/flexprice/internal/clock"
	domainPromise "github.com/flexprice/flexprice/internal/domain/promise"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type promiseRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewPromiseRepository(client postgres.IClient, log *logger.Logger) domainPromise.Repository {
	return &promiseRepository{client: client, log: log}
}

func (r *promiseRepository) CreateMany(ctx context.Context, promises []*domainPromise.Promise) error {
	if len(promises) == 0 {
		return nil
	}
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "create_promises", map[string]interface{}{"promises": len(promises)})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	builders := make([]*ent.PromiseCreate, 0, len(promises))
	for _, p := range promises {
		builders = append(builders, client.Promise.Create().
			SetID(p.ID).
			SetTenantID(types.GetTenantID(ctx)).
			SetEnvironmentID(types.GetEnvironmentID(ctx)).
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
			SetCreatedAt(p.CreatedAt).
			SetUpdatedAt(p.UpdatedAt).
			SetCreatedBy(p.CreatedBy).
			SetUpdatedBy(p.UpdatedBy))
	}
	if _, err := client.Promise.CreateBulk(builders...).Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).WithHint("This promise was already recorded").Mark(ierr.ErrAlreadyExists)
		}
		return dbError(err, "Failed to save the promise")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *promiseRepository) Get(ctx context.Context, id string) (*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "get_promise", map[string]interface{}{"promise_id": id})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).Promise.Query().Where(r.scope(ctx), entpromise.ID(id)).Only(ctx)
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
	rows, err := client.QueryContext(ctx,
		`SELECT id FROM promises WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to lock the promise")
	}
	if _, err := scanOneString(rows, "Failed to lock the promise"); err != nil {
		SetSpanError(span, err)
		if ierr.IsNotFound(err) {
			return nil, promiseError(&ent.NotFoundError{}, id)
		}
		return nil, err
	}
	row, err := client.Promise.Query().Where(r.scope(ctx), entpromise.ID(id)).Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, promiseError(err, id)
	}
	SetSpanSuccess(span)
	return domainPromise.FromEnt(row), nil
}

func (r *promiseRepository) ListByInvoice(ctx context.Context, invoiceID string) ([]*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "list_promises_by_invoice", map[string]interface{}{"invoice_id": invoiceID})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).Promise.Query().
		Where(r.scope(ctx), entpromise.InvoiceID(invoiceID)).
		Order(ent.Desc(entpromise.FieldCreatedAt), ent.Asc(entpromise.FieldTrancheIndex)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the invoice's promises")
	}
	SetSpanSuccess(span)
	return domainPromise.FromEntList(rows), nil
}

func (r *promiseRepository) ListOpenByInvoices(ctx context.Context, invoiceIDs []string) ([]*domainPromise.Promise, error) {
	if len(invoiceIDs) == 0 {
		return nil, nil
	}
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "list_open_promises_by_invoices", map[string]interface{}{"invoices": len(invoiceIDs)})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).Promise.Query().
		Where(r.scope(ctx), entpromise.InvoiceIDIn(invoiceIDs...), entpromise.StateIn(types.OpenPromiseStates()...)).
		Order(ent.Desc(entpromise.FieldCreatedAt), ent.Asc(entpromise.FieldTrancheIndex)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the invoices' promises")
	}
	SetSpanSuccess(span)
	return domainPromise.FromEntList(rows), nil
}

func (r *promiseRepository) ResolveForInvoice(ctx context.Context, invoiceID string, from []types.PromiseState, state types.PromiseState, reason types.PromiseResolvedReason) ([]*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "resolve_invoice_promises", map[string]interface{}{"invoice_id": invoiceID, "state": state})
	defer FinishSpan(span)

	now := clock.Now()
	rows, err := r.client.Writer(ctx).Promise.Update().
		Where(r.scope(ctx), entpromise.InvoiceID(invoiceID), entpromise.StateIn(from...)).
		SetState(state).
		SetResolvedReason(reason).
		SetResolvedAt(now).
		SetUpdatedAt(now).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to update the invoice's promises")
	}
	SetSpanSuccess(span)
	return domainPromise.FromEntList(rows), nil
}

func (r *promiseRepository) Update(ctx context.Context, p *domainPromise.Promise, previous types.PromiseState) error {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "update_promise", map[string]interface{}{"promise_id": p.ID})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).Promise.UpdateOneID(p.ID).
		Where(r.scope(ctx), entpromise.State(previous)).
		SetState(p.State).
		SetNillablePromisedDate(p.PromisedDate).
		SetGraceDays(p.GraceDays).
		SetNillableGraceUntil(p.GraceUntil).
		SetNillableResolvedAt(p.ResolvedAt).
		SetNillableResolvedReason(p.ResolvedReason).
		SetNillableNote(p.Note).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if _, err := update.Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("This promise was changed by someone else. Reload and try again.").
				WithReportableDetails(map[string]interface{}{"promise_id": p.ID}).
				Mark(ierr.ErrVersionConflict)
		}
		return dbError(err, "Failed to update the promise")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *promiseRepository) HoldsReminders(ctx context.Context, invoiceID string, now time.Time) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "promise_holds_reminders", map[string]interface{}{"invoice_id": invoiceID})
	defer FinishSpan(span)

	held, err := r.client.Writer(ctx).Promise.Query().
		Where(
			r.scope(ctx),
			entpromise.InvoiceID(invoiceID),
			entpromise.Or(
				entpromise.State(types.PromiseStateNeedsDate),
				entpromise.And(entpromise.State(types.PromiseStateActive), entpromise.GraceUntilGT(now)),
			),
		).
		Exist(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to read the invoice's promises")
	}
	SetSpanSuccess(span)
	return held, nil
}

// ListExpiredActive is a cross-tenant read for the grace sweep, which writes each promise scoped to its tenant.
func (r *promiseRepository) ListExpiredActive(ctx context.Context, now time.Time, limit int) ([]*domainPromise.Promise, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "promise", "list_expired_active_promises", map[string]interface{}{"limit": limit})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).Promise.Query().
		Where(
			entpromise.Status(string(types.StatusPublished)),
			entpromise.State(types.PromiseStateActive),
			entpromise.GraceUntilLT(now),
		).
		Order(ent.Asc(entpromise.FieldGraceUntil)).
		Limit(limit).
		Select(entpromise.FieldID, entpromise.FieldTenantID, entpromise.FieldEnvironmentID, entpromise.FieldInvoiceID).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to list expired promises")
	}
	out := make([]*domainPromise.Promise, 0, len(rows))
	for _, row := range rows {
		out = append(out, &domainPromise.Promise{
			ID: row.ID, EnvironmentID: row.EnvironmentID, InvoiceID: row.InvoiceID, BaseModel: types.BaseModel{TenantID: row.TenantID},
		})
	}
	SetSpanSuccess(span)
	return out, nil
}

// scope is the tenant, environment and live-record filter every in-tenant query carries.
func (r *promiseRepository) scope(ctx context.Context) predicate.Promise {
	return entpromise.And(
		entpromise.TenantID(types.GetTenantID(ctx)),
		entpromise.EnvironmentID(types.GetEnvironmentID(ctx)),
		entpromise.Status(string(types.StatusPublished)),
	)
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
