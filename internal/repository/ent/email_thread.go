package ent

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/emailthread"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	domainEmailThread "github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type emailThreadRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts EmailThreadQueryOptions
}

func NewEmailThreadRepository(client postgres.IClient, log *logger.Logger) domainEmailThread.Repository {
	return &emailThreadRepository{client: client, log: log, queryOpts: EmailThreadQueryOptions{}}
}

func (r *emailThreadRepository) Create(ctx context.Context, t *domainEmailThread.EmailThread) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "create", map[string]interface{}{"email_thread_id": t.ID})
	defer FinishSpan(span)

	if t.EnvironmentID == "" {
		t.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	_, err := r.client.Writer(ctx).EmailThread.Create().
		SetID(t.ID).
		SetTenantID(t.TenantID).
		SetEnvironmentID(t.EnvironmentID).
		SetStatus(string(t.Status)).
		SetEntityType(t.EntityType).
		SetEntityID(t.EntityID).
		SetNillableConnectionID(t.ConnectionID).
		SetProvider(t.Provider).
		SetProviderThreadID(t.ProviderThreadID).
		SetNillableSubject(t.Subject).
		SetThreadStatus(t.ThreadStatus).
		SetNillableLastMessageAt(t.LastMessageAt).
		SetAwaitingReply(t.AwaitingReply).
		SetNillableLastExchangeAt(t.LastExchangeAt).
		SetReplyCount(t.ReplyCount).
		SetNillableLastReplyAt(t.LastReplyAt).
		SetCreatedAt(t.CreatedAt).
		SetUpdatedAt(t.UpdatedAt).
		SetCreatedBy(t.CreatedBy).
		SetUpdatedBy(t.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if conflict := threadConflict(err, t); conflict != nil {
			return conflict
		}
		return ierr.WithError(err).WithHint("Failed to record the email thread").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) Get(ctx context.Context, id string) (*domainEmailThread.EmailThread, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "get", map[string]interface{}{"email_thread_id": id})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).EmailThread.Query().
		Where(
			emailthread.ID(id),
			emailthread.TenantID(types.GetTenantID(ctx)),
			emailthread.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, threadNotFoundOrDatabase(err, id)
	}
	SetSpanSuccess(span)
	return domainEmailThread.FromEnt(row), nil
}

func (r *emailThreadRepository) GetForUpdate(ctx context.Context, id string) (*domainEmailThread.EmailThread, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "get_for_update", map[string]interface{}{"email_thread_id": id})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	// Raw only for the row lock: ent here is generated without the sql/lock feature.
	rows, err := client.QueryContext(ctx, `SELECT id FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the email thread").Mark(ierr.ErrDatabase)
	}
	found, err := drainRows(rows)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock the email thread").Mark(ierr.ErrDatabase)
	}
	if !found {
		return nil, ierr.NewError("email thread not found").WithHint("Email thread was not found").
			WithReportableDetails(map[string]any{"email_thread_id": id}).Mark(ierr.ErrNotFound)
	}
	row, err := client.EmailThread.Query().
		Where(
			emailthread.ID(id),
			emailthread.TenantID(types.GetTenantID(ctx)),
			emailthread.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, threadNotFoundOrDatabase(err, id)
	}
	SetSpanSuccess(span)
	return domainEmailThread.FromEnt(row), nil
}

// drainRows reports whether rows held a row, closing them so the connection can be reused.
func drainRows(rows *sql.Rows) (bool, error) {
	found := rows.Next()
	err := rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return found, err
}

func (r *emailThreadRepository) Update(ctx context.Context, t *domainEmailThread.EmailThread) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "update", map[string]interface{}{"email_thread_id": t.ID})
	defer FinishSpan(span)

	u := r.client.Writer(ctx).EmailThread.UpdateOneID(t.ID).
		Where(
			emailthread.TenantID(types.GetTenantID(ctx)),
			emailthread.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetThreadStatus(t.ThreadStatus).
		SetAwaitingReply(t.AwaitingReply).
		SetReplyCount(t.ReplyCount).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if t.Status != "" {
		u.SetStatus(string(t.Status))
	}
	setOrClearField(t.Subject, u.SetSubject, u.ClearSubject)
	setOrClearField(t.LastMessageAt, u.SetLastMessageAt, u.ClearLastMessageAt)
	setOrClearField(t.LastExchangeAt, u.SetLastExchangeAt, u.ClearLastExchangeAt)
	setOrClearField(t.LastReplyAt, u.SetLastReplyAt, u.ClearLastReplyAt)
	if _, err := u.Save(ctx); err != nil {
		SetSpanError(span, err)
		if conflict := threadConflict(err, t); conflict != nil {
			return conflict // restoring an archived thread whose provider thread another live one now holds
		}
		return threadNotFoundOrDatabase(err, t.ID)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) List(ctx context.Context, filter *types.EmailThreadFilter) ([]*domainEmailThread.EmailThread, error) {
	if filter == nil {
		filter = types.NewEmailThreadFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "list", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).EmailThread.Query())
	query = ApplySorting(query, filter, r.queryOpts)
	query = ApplyPagination(query, filter, r.queryOpts)
	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list email threads").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainEmailThread.FromEntList(rows), nil
}

func (r *emailThreadRepository) Count(ctx context.Context, filter *types.EmailThreadFilter) (int, error) {
	if filter == nil {
		filter = types.NewEmailThreadFilter()
	}
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "count", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	count, err := r.queryOpts.applyFilter(ctx, filter, r.client.Reader(ctx).EmailThread.Query()).Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to count email threads").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return count, nil
}

// emailThreadPrimaryKey is the email_threads primary key constraint, matched on pq.Error.Constraint.
const emailThreadPrimaryKey = "email_threads_pkey"

// threadConflict maps a uniqueness violation on the thread's id or live provider thread to ErrAlreadyExists, or
// returns nil for any other error.
func threadConflict(err error, t *domainEmailThread.EmailThread) error {
	var pqErr *pq.Error
	if !ent.IsConstraintError(err) || !errors.As(err, &pqErr) {
		return nil
	}
	switch pqErr.Constraint {
	case schema.Idx_email_threads_provider_thread:
		return ierr.WithError(err).WithHint("This provider thread is already recorded").
			WithReportableDetails(map[string]any{"provider_thread_id": t.ProviderThreadID}).Mark(ierr.ErrAlreadyExists)
	case emailThreadPrimaryKey:
		return ierr.WithError(err).WithHint("An email thread with this id already exists").
			WithReportableDetails(map[string]any{"email_thread_id": t.ID}).Mark(ierr.ErrAlreadyExists)
	}
	return nil
}

func threadNotFoundOrDatabase(err error, id string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).WithHint("Email thread was not found").
			WithReportableDetails(map[string]any{"email_thread_id": id}).Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).WithHint("Failed to load the email thread").Mark(ierr.ErrDatabase)
}

type EmailThreadQuery = *ent.EmailThreadQuery

// EmailThreadQueryOptions implements query options for email thread filtering and sorting.
type EmailThreadQueryOptions struct{}

func (o EmailThreadQueryOptions) ApplyTenantFilter(ctx context.Context, query EmailThreadQuery) EmailThreadQuery {
	return query.Where(emailthread.TenantID(types.GetTenantID(ctx)))
}

func (o EmailThreadQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query EmailThreadQuery) EmailThreadQuery {
	return query.Where(emailthread.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o EmailThreadQueryOptions) ApplyStatusFilter(query EmailThreadQuery, status string) EmailThreadQuery {
	if status == "" {
		return query.Where(emailthread.Status(string(types.StatusPublished)))
	}
	return query.Where(emailthread.Status(status))
}

func (o EmailThreadQueryOptions) ApplySortFilter(query EmailThreadQuery, field string, order string) EmailThreadQuery {
	field = o.GetFieldName(field)
	if field == "" {
		field = emailthread.FieldCreatedAt
	}
	if order == types.OrderAsc {
		return query.Order(ent.Asc(field), ent.Asc(emailthread.FieldID))
	}
	return query.Order(ent.Desc(field), ent.Desc(emailthread.FieldID))
}

func (o EmailThreadQueryOptions) ApplyPaginationFilter(query EmailThreadQuery, limit int, offset int) EmailThreadQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o EmailThreadQueryOptions) GetFieldName(field string) string {
	if emailthread.ValidColumn(field) {
		return field
	}
	return ""
}

// applyFilter scopes to the tenant and environment in ctx unless the filter reads across tenants, then applies the
// status and field filters.
func (o EmailThreadQueryOptions) applyFilter(ctx context.Context, f *types.EmailThreadFilter, query EmailThreadQuery) EmailThreadQuery {
	if !f.AcrossTenants {
		query = o.ApplyEnvironmentFilter(ctx, o.ApplyTenantFilter(ctx, query))
	}
	query = o.ApplyStatusFilter(query, f.GetStatus())
	if f.EntityType != "" {
		query = query.Where(emailthread.EntityType(f.EntityType))
	}
	if len(f.EntityIDs) > 0 {
		query = query.Where(emailthread.EntityIDIn(f.EntityIDs...))
	}
	if len(f.ThreadIDs) > 0 {
		query = query.Where(emailthread.IDIn(f.ThreadIDs...))
	}
	if len(f.ConnectionIDs) > 0 {
		query = query.Where(emailthread.ConnectionIDIn(f.ConnectionIDs...))
	}
	if f.Provider != "" {
		query = query.Where(emailthread.ProviderEQ(f.Provider))
	}
	if len(f.ProviderThreadIDs) > 0 {
		query = query.Where(emailthread.ProviderThreadIDIn(f.ProviderThreadIDs...))
	}
	if len(f.ThreadStatuses) > 0 {
		query = query.Where(emailthread.ThreadStatusIn(f.ThreadStatuses...))
	}
	return query
}
