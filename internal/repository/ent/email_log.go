package ent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/lib/pq"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/emaillog"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	domainEmailLog "github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type emailLogRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts EmailLogQueryOptions
}

func NewEmailLogRepository(client postgres.IClient, log *logger.Logger) domainEmailLog.Repository {
	return &emailLogRepository{client: client, log: log, queryOpts: EmailLogQueryOptions{}}
}

func (r *emailLogRepository) Create(ctx context.Context, e *domainEmailLog.EmailLog) error {
	span := StartRepositorySpan(ctx, "email_log", "create", map[string]interface{}{
		"email_log_id": e.ID,
		"entity_id":    e.EntityID,
	})
	defer FinishSpan(span)

	if e.EnvironmentID == "" {
		e.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if e.Direction == "" {
		e.Direction = types.EmailDirectionOutbound
	}

	create := r.client.Writer(ctx).EmailLog.Create().
		SetID(e.ID).
		SetEntityType(e.EntityType).
		SetEntityID(e.EntityID).
		SetCustomerID(e.CustomerID).
		SetTemplateKey(e.TemplateKey).
		SetTrigger(e.Trigger).
		SetFromAddress(e.FromAddress).
		SetReplyTo(e.ReplyTo).
		SetToAddresses(e.ToAddresses).
		SetCcAddresses(e.CCAddresses).
		SetSubject(e.Subject).
		SetProvider(e.Provider).
		SetNillableProviderMessageID(e.ProviderMessageID).
		SetDeliveryStatus(e.DeliveryStatus).
		SetNillableStatusReason(e.StatusReason).
		SetNillableSentAt(e.SentAt).
		SetNillableDeliveredAt(e.DeliveredAt).
		SetNillableIdempotencyKey(e.IdempotencyKey).
		SetMetadata(e.Metadata).
		SetStatus(string(e.Status)).
		SetTenantID(e.TenantID).
		SetEnvironmentID(e.EnvironmentID).
		SetCreatedAt(e.CreatedAt).
		SetUpdatedAt(e.UpdatedAt).
		SetCreatedBy(e.CreatedBy).
		SetUpdatedBy(e.UpdatedBy).
		SetDirection(e.Direction).
		SetNillableEmailThreadID(e.EmailThreadID).
		SetNillableConnectionID(e.ConnectionID).
		SetNillableFromName(e.FromName).
		SetNillableBodyText(e.BodyText).
		SetNillableAnsweredEmailLogID(e.AnsweredEmailLogID).
		SetNillableNextAttemptAt(e.NextAttemptAt).
		SetNillablePendingProviderThreadID(e.PendingProviderThreadID).
		SetNillablePendingProviderThreadCursor(e.PendingProviderThreadCursor)
	if e.Attachments != nil {
		create = create.SetAttachments(e.Attachments)
	}
	_, err := create.Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) {
			switch pqErr.Constraint {
			case schema.Idx_email_log_auto_once:
				return ierr.WithError(err).
					WithHint("An automatic email was already sent for this document").
					WithReportableDetails(map[string]any{"entity_id": e.EntityID, "template_key": e.TemplateKey}).
					Mark(ierr.ErrAlreadyExists)
			case schema.Idx_email_log_idempotency_key:
				return ierr.WithError(err).
					WithHint("An email with this idempotency key already exists").
					WithReportableDetails(map[string]any{"idempotency_key": lo.FromPtr(e.IdempotencyKey)}).
					Mark(ierr.ErrAlreadyExists)
			case schema.Idx_email_log_provider_message:
				return ierr.WithError(err).
					WithHint("This provider message is already stored").
					WithReportableDetails(map[string]any{"provider_message_id": lo.FromPtr(e.ProviderMessageID)}).
					Mark(ierr.ErrAlreadyExists)
			}
		}
		r.log.Error(ctx, "error creating email log", "error", err, "email_log_id", e.ID, "entity_id", e.EntityID)
		return ierr.WithError(err).
			WithHint("Failed to create email log").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailLogRepository) Get(ctx context.Context, id string) (*domainEmailLog.EmailLog, error) {
	span := StartRepositorySpan(ctx, "email_log", "get", map[string]interface{}{"email_log_id": id})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).EmailLog.Query().
		Where(
			emaillog.ID(id),
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"email_log_id": id})
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEnt(row), nil
}

func (r *emailLogRepository) GetByIdempotencyKey(ctx context.Context, key string) (*domainEmailLog.EmailLog, error) {
	span := StartRepositorySpan(ctx, "email_log", "get_by_idempotency_key", map[string]interface{}{"idempotency_key": key})
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).EmailLog.Query().
		Where(
			emaillog.IdempotencyKey(key),
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
			emaillog.DirectionEQ(types.EmailDirectionOutbound),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"idempotency_key": key})
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEnt(row), nil
}

func (r *emailLogRepository) GetForUpdate(ctx context.Context, id string) (*domainEmailLog.EmailLog, error) {
	span := StartRepositorySpan(ctx, "email_log", "get_for_update", map[string]interface{}{"email_log_id": id})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	lockQuery := `SELECT id FROM email_logs WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE`
	rows, err := client.QueryContext(ctx, lockQuery, id, tenantID, environmentID)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to lock email log").Mark(ierr.ErrDatabase)
	}
	// Must be drained and closed before reusing the connection for the load below.
	hasRow := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort, error non-fatal
	if rowErr != nil {
		SetSpanError(span, rowErr)
		return nil, ierr.WithError(rowErr).WithHint("Failed to lock email log").Mark(ierr.ErrDatabase)
	}
	if !hasRow {
		return nil, ierr.NewError("email log not found").
			WithHint("Email log was not found").
			WithReportableDetails(map[string]any{"email_log_id": id}).
			Mark(ierr.ErrNotFound)
	}

	row, err := client.EmailLog.Query().
		Where(
			emaillog.ID(id),
			emaillog.TenantID(tenantID),
			emaillog.EnvironmentID(environmentID),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"email_log_id": id})
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEnt(row), nil
}

func (r *emailLogRepository) Update(ctx context.Context, e *domainEmailLog.EmailLog) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "update", map[string]interface{}{"email_log_id": e.ID})
	defer FinishSpan(span)

	u := r.client.Writer(ctx).EmailLog.UpdateOneID(e.ID).
		Where(
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetProvider(e.Provider).
		SetFromAddress(e.FromAddress).
		SetReplyTo(e.ReplyTo).
		SetTemplateKey(e.TemplateKey).
		SetTrigger(e.Trigger).
		SetDirection(lo.CoalesceOrEmpty(e.Direction, types.EmailDirectionOutbound)).
		SetDeliveryStatus(e.DeliveryStatus).
		SetMetadata(e.Metadata).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if e.Status != "" {
		u.SetStatus(string(e.Status))
	}
	setOrClearField(e.ProviderMessageID, u.SetProviderMessageID, u.ClearProviderMessageID)
	setOrClearField(e.StatusReason, u.SetStatusReason, u.ClearStatusReason)
	setOrClearField(e.SentAt, u.SetSentAt, u.ClearSentAt)
	setOrClearField(e.DeliveredAt, u.SetDeliveredAt, u.ClearDeliveredAt)
	setOrClearField(e.EmailThreadID, u.SetEmailThreadID, u.ClearEmailThreadID)
	setOrClearField(e.ConnectionID, u.SetConnectionID, u.ClearConnectionID)
	setOrClearField(e.FromName, u.SetFromName, u.ClearFromName)
	setOrClearField(e.BodyText, u.SetBodyText, u.ClearBodyText)
	setOrClearField(e.NextAttemptAt, u.SetNextAttemptAt, u.ClearNextAttemptAt)
	setOrClearField(e.PendingProviderThreadID, u.SetPendingProviderThreadID, u.ClearPendingProviderThreadID)
	setOrClearField(e.PendingProviderThreadCursor, u.SetPendingProviderThreadCursor, u.ClearPendingProviderThreadCursor)
	if e.Attachments == nil {
		u.ClearAttachments()
	} else {
		u.SetAttachments(e.Attachments)
	}
	if _, err := u.Save(ctx); err != nil {
		SetSpanError(span, err)
		return r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"email_log_id": e.ID})
	}
	SetSpanSuccess(span)
	return nil
}

// setOrClearField sets an optional column to v, or clears it when v is nil.
func setOrClearField[T any, R any](v *T, set func(T) R, clear func() R) {
	if v != nil {
		set(*v)
		return
	}
	clear()
}

func (r *emailLogRepository) List(ctx context.Context, filter *types.EmailLogFilter) ([]*domainEmailLog.EmailLog, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	span := StartRepositorySpan(ctx, "email_log", "list", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.applyScope(ctx, filter, r.client.Reader(ctx).EmailLog.Query())
	query = r.queryOpts.applyEntityQueryOptions(filter, query)
	query = ApplySorting(query, filter, r.queryOpts)
	query = ApplyPagination(query, filter, r.queryOpts)

	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list email logs").
			WithReportableDetails(map[string]any{"filter": filter}).
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEntList(rows), nil
}

func (r *emailLogRepository) Count(ctx context.Context, filter *types.EmailLogFilter) (int, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	span := StartRepositorySpan(ctx, "email_log", "count", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.applyScope(ctx, filter, r.client.Reader(ctx).EmailLog.Query())
	query = r.queryOpts.applyEntityQueryOptions(filter, query)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count email logs").
			WithReportableDetails(map[string]any{"filter": filter}).
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return count, nil
}

func (r *emailLogRepository) ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error) {
	span := StartRepositorySpan(ctx, "email_log", "list_environments_with_queued", nil)
	defer FinishSpan(span)

	var envs []types.TenantEnvironment
	err := r.client.Reader(ctx).EmailLog.Query().
		Where(
			emaillog.Status(string(types.StatusPublished)),
			emaillog.DeliveryStatus(types.EmailDeliveryStatusQueued),
			emaillog.DirectionEQ(types.EmailDirectionOutbound),
		).
		GroupBy(emaillog.FieldTenantID, emaillog.FieldEnvironmentID).
		Scan(ctx, &envs)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list environments with queued emails").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return envs, nil
}

func (r *emailLogRepository) ListQueued(ctx context.Context, limit int) ([]*domainEmailLog.EmailLog, error) {
	span := StartRepositorySpan(ctx, "email_log", "list_queued", map[string]interface{}{"limit": limit})
	defer FinishSpan(span)

	now := clock.Now()
	rows, err := r.client.Reader(ctx).EmailLog.Query().
		Where(
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
			emaillog.Status(string(types.StatusPublished)),
			emaillog.DeliveryStatus(types.EmailDeliveryStatusQueued),
			emaillog.DirectionEQ(types.EmailDirectionOutbound),
			// A console reply is sent and recorded by its request, which owns its log; one left queued may have gone
			// out, and the dispatcher has no composer for it.
			emaillog.TemplateKeyNEQ(types.EmailTemplateDunningReply),
			// An email waiting out a rate limit is left out, so a long wait cannot fill every batch and hold back ready
			// emails behind it. It comes back once its wait ends, or once it is a day old so the 24-hour send deadline
			// still fails it.
			emaillog.Or(
				emaillog.NextAttemptAtIsNil(),
				emaillog.NextAttemptAtLTE(now),
				emaillog.CreatedAtLTE(now.Add(-24*time.Hour)),
			),
		).
		Order(
			func(s *sql.Selector) {
				s.OrderExpr(sql.Expr(fmt.Sprintf("CASE WHEN %s = '%s' THEN 0 ELSE 1 END", s.C(emaillog.FieldTrigger), types.EmailTriggerManual)))
			},
			ent.Asc(emaillog.FieldCreatedAt),
		).
		Limit(limit).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list queued emails").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainEmailLog.FromEntList(rows), nil
}

// applyScope keeps the tenant and environment in ctx unless the filter reads across tenants, and published emails
// unless it asks for any status or names one.
func (r *emailLogRepository) applyScope(ctx context.Context, f *types.EmailLogFilter, query EmailLogQuery) EmailLogQuery {
	if !f.AcrossTenants {
		query = r.queryOpts.ApplyEnvironmentFilter(ctx, r.queryOpts.ApplyTenantFilter(ctx, query))
	}
	if !f.AnyStatus {
		query = r.queryOpts.ApplyStatusFilter(query, f.GetStatus())
	}
	return query
}

func (r *emailLogRepository) notFoundOrDatabase(err error, hint string, details map[string]any) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).WithHint(hint).WithReportableDetails(details).Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).WithHint("Failed to load email log").Mark(ierr.ErrDatabase)
}

type EmailLogQuery = *ent.EmailLogQuery

// EmailLogQueryOptions implements query options for email log filtering and sorting.
type EmailLogQueryOptions struct{}

func (o EmailLogQueryOptions) ApplyTenantFilter(ctx context.Context, query EmailLogQuery) EmailLogQuery {
	return query.Where(emaillog.TenantID(types.GetTenantID(ctx)))
}

func (o EmailLogQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query EmailLogQuery) EmailLogQuery {
	return query.Where(emaillog.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o EmailLogQueryOptions) ApplyStatusFilter(query EmailLogQuery, status string) EmailLogQuery {
	if status == "" {
		return query.Where(emaillog.Status(string(types.StatusPublished)))
	}
	return query.Where(emaillog.Status(status))
}

func (o EmailLogQueryOptions) ApplySortFilter(query EmailLogQuery, field string, order string) EmailLogQuery {
	field = o.GetFieldName(field)
	if field == "" {
		field = emaillog.FieldCreatedAt
	}
	if order == types.OrderAsc {
		return query.Order(ent.Asc(field), ent.Asc(emaillog.FieldID))
	}
	return query.Order(ent.Desc(field), ent.Desc(emaillog.FieldID))
}

func (o EmailLogQueryOptions) ApplyPaginationFilter(query EmailLogQuery, limit int, offset int) EmailLogQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o EmailLogQueryOptions) GetFieldName(field string) string {
	if emaillog.ValidColumn(field) {
		return field
	}
	return ""
}

func (o EmailLogQueryOptions) applyEntityQueryOptions(f *types.EmailLogFilter, query EmailLogQuery) EmailLogQuery {
	if f.EntityType != "" {
		query = query.Where(emaillog.EntityType(f.EntityType))
	}
	if len(f.EntityIDs) > 0 {
		query = query.Where(emaillog.EntityIDIn(f.EntityIDs...))
	}
	if len(f.CustomerIDs) > 0 {
		query = query.Where(emaillog.CustomerIDIn(f.CustomerIDs...))
	}
	if len(f.DeliveryStatuses) > 0 {
		query = query.Where(emaillog.DeliveryStatusIn(f.DeliveryStatuses...))
	}
	if len(f.Triggers) > 0 {
		query = query.Where(emaillog.TriggerIn(f.Triggers...))
	}
	if !f.AllDirections {
		query = query.Where(emaillog.DirectionEQ(f.GetDirection()))
	}
	query = o.applyConversationOptions(f, query)
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(emaillog.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(emaillog.CreatedAtLTE(*f.EndTime))
		}
	}
	return query
}

// applyConversationOptions applies the filters services use to read conversations and their pending work.
func (o EmailLogQueryOptions) applyConversationOptions(f *types.EmailLogFilter, query EmailLogQuery) EmailLogQuery {
	if len(f.EmailThreadIDs) > 0 {
		query = query.Where(emaillog.EmailThreadIDIn(f.EmailThreadIDs...))
	}
	if len(f.ConnectionIDs) > 0 {
		query = query.Where(emaillog.ConnectionIDIn(f.ConnectionIDs...))
	}
	if len(f.TemplateKeys) > 0 {
		query = query.Where(emaillog.TemplateKeyIn(f.TemplateKeys...))
	}
	if f.Provider != "" {
		query = query.Where(emaillog.ProviderEQ(f.Provider))
	}
	if len(f.ProviderMessageIDs) > 0 {
		query = query.Where(emaillog.ProviderMessageIDIn(f.ProviderMessageIDs...))
	}
	if f.SentOnly {
		query = query.Where(emaillog.SentAtNotNil())
	}
	if f.HasPendingProviderThread {
		query = query.Where(emaillog.PendingProviderThreadIDNotNil())
	}
	if len(f.PendingProviderThreadIDs) > 0 {
		query = query.Where(emaillog.PendingProviderThreadIDIn(f.PendingProviderThreadIDs...))
	}
	if f.RetryWaitingAt != nil {
		query = query.Where(emaillog.NextAttemptAtGT(*f.RetryWaitingAt))
	}
	if len(f.ExcludeConnectionIDs) > 0 {
		query = query.Where(emaillog.Or(emaillog.ConnectionIDIsNil(), emaillog.ConnectionIDNotIn(f.ExcludeConnectionIDs...)))
	}
	for _, key := range f.MetadataTrue {
		query = query.Where(metadataFlag(key, "="))
	}
	for _, key := range f.MetadataNotTrue {
		query = query.Where(metadataFlag(key, "IS DISTINCT FROM"))
	}
	return query
}

// metadataFlag compares a metadata key with "true"; IS DISTINCT FROM also keeps rows without the key.
func metadataFlag(key, op string) predicate.EmailLog {
	return func(s *sql.Selector) {
		s.Where(sql.P(func(b *sql.Builder) {
			b.WriteString("(" + s.C(emaillog.FieldMetadata) + " ->> ").Arg(key).WriteString(") " + op + " 'true'")
		}))
	}
}
