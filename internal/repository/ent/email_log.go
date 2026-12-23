package ent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/lib/pq"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/emaillog"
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
		SetNillableAnsweredEmailLogID(e.AnsweredEmailLogID)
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
	span := StartRepositorySpan(ctx, "email_log", "update", map[string]interface{}{"email_log_id": e.ID})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).EmailLog.UpdateOneID(e.ID).
		Where(
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetNillableProviderMessageID(e.ProviderMessageID).
		SetDeliveryStatus(e.DeliveryStatus).
		SetNillableStatusReason(e.StatusReason).
		SetNillableSentAt(e.SentAt).
		SetNillableDeliveredAt(e.DeliveredAt).
		SetMetadata(e.Metadata).
		SetNillableEmailThreadID(e.EmailThreadID).
		SetNillableFromName(e.FromName).
		SetNillableBodyText(e.BodyText).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if e.Attachments != nil {
		update = update.SetAttachments(e.Attachments)
	}
	_, err := update.Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"email_log_id": e.ID})
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailLogRepository) SwitchSender(ctx context.Context, e *domainEmailLog.EmailLog) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "switch_sender", map[string]interface{}{"email_log_id": e.ID})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).EmailLog.UpdateOneID(e.ID).
		Where(
			emaillog.TenantID(types.GetTenantID(ctx)),
			emaillog.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetProvider(e.Provider).
		SetFromAddress(e.FromAddress).
		SetReplyTo(e.ReplyTo).
		SetMetadata(e.Metadata).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if e.ConnectionID == nil {
		update = update.ClearConnectionID()
	} else {
		update = update.SetConnectionID(*e.ConnectionID)
	}
	_, err := update.Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return r.notFoundOrDatabase(err, "Email log was not found", map[string]any{"email_log_id": e.ID})
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailLogRepository) List(ctx context.Context, filter *types.EmailLogFilter) ([]*domainEmailLog.EmailLog, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	span := StartRepositorySpan(ctx, "email_log", "list", map[string]interface{}{"filter": filter})
	defer FinishSpan(span)

	query := r.queryOpts.applyEntityQueryOptions(filter, r.client.Reader(ctx).EmailLog.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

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

	query := ApplyBaseFilters(ctx, r.client.Reader(ctx).EmailLog.Query(), filter, r.queryOpts)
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
			// A mailbox email waiting out a rate limit is left out, so a long wait cannot fill every batch and hold
			// back ready emails behind it. It comes back once its wait ends, once it is a day old (so the 24-hour send
			// deadline still fails it), or once its mailbox is no longer usable, so it can fall back to the shared sender.
			func(s *sql.Selector) {
				s.Where(sql.ExprP(fmt.Sprintf(
					`NOT (COALESCE(NULLIF(%[1]s->>'nylas_retry_not_before', ''), '-infinity')::timestamptz > now() AND %[2]s > now() - interval '24 hours'
					  AND EXISTS (SELECT 1 FROM connections c WHERE c.id = %[5]s AND c.tenant_id = %[3]s
					    AND c.environment_id = %[4]s AND c.provider_type = 'nylas' AND c.status = 'published'
					    AND COALESCE(c.metadata->>'sender_status', '') <> 'reauth_required'))`,
					s.C(emaillog.FieldMetadata), s.C(emaillog.FieldCreatedAt), s.C(emaillog.FieldTenantID), s.C(emaillog.FieldEnvironmentID),
					s.C(emaillog.FieldConnectionID))))
			},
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

func (r *emailLogRepository) RecordThreadMessage(ctx context.Context, e *domainEmailLog.EmailLog) (string, bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "record_thread_message", map[string]interface{}{"email_thread_id": lo.FromPtr(e.EmailThreadID)})
	defer FinishSpan(span)

	id, recorded, err := r.recordThreadMessage(ctx, e)
	if err != nil {
		SetSpanError(span, err)
		return "", false, err
	}
	SetSpanSuccess(span)
	return id, recorded, nil
}

func (r *emailLogRepository) recordThreadMessage(ctx context.Context, e *domainEmailLog.EmailLog) (string, bool, error) {
	threadID, providerMessageID := lo.FromPtr(e.EmailThreadID), lo.FromPtr(e.ProviderMessageID)
	if existing, err := r.threadMessageID(ctx, threadID, providerMessageID); err == nil {
		return existing, false, nil
	} else if !ierr.IsNotFound(err) {
		return "", false, err
	}

	to, err := json.Marshal(e.ToAddresses)
	if err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to record the email").Mark(ierr.ErrValidation)
	}
	var attachments []byte
	if len(e.Attachments) > 0 {
		if attachments, err = json.Marshal(e.Attachments); err != nil {
			return "", false, ierr.WithError(err).WithHint("Failed to record the email").Mark(ierr.ErrValidation)
		}
	}
	metadata, err := json.Marshal(lo.Assign(types.Metadata{}, e.Metadata))
	if err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to record the email").Mark(ierr.ErrValidation)
	}
	// Created with the statement's own clock, so messages recorded in one transaction keep their recording order.
	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		INSERT INTO email_logs (id, tenant_id, environment_id, status, entity_type, entity_id, customer_id, template_key,
		                        trigger, from_address, reply_to, to_addresses, subject, provider, provider_message_id,
		                        delivery_status, sent_at, direction, email_thread_id, connection_id, from_name, body_text,
		                        attachments, metadata, created_at, updated_at, created_by, updated_by)
		VALUES ($1, $2, $3, 'published', $4, $5, $6, $7, $8, lower($9), lower($10), $11, $12, $13, NULLIF($14, ''), $15, $16,
		        $17, $18, NULLIF($19, ''), NULLIF($20, ''), $21, $22::jsonb, $24::jsonb, clock_timestamp(), clock_timestamp(), $23, $23)
		ON CONFLICT DO NOTHING`,
		e.ID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), e.EntityType, e.EntityID, e.CustomerID, e.TemplateKey,
		e.Trigger, e.FromAddress, e.ReplyTo, to, e.Subject, e.Provider, providerMessageID,
		e.DeliveryStatus, e.SentAt, e.Direction, threadID, lo.FromPtr(e.ConnectionID), lo.FromPtr(e.FromName), lo.FromPtr(e.BodyText),
		nullableJSON(attachments), types.GetUserID(ctx), metadata)
	if err != nil {
		return "", false, dbError(err, "Failed to record the email")
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return e.ID, true, nil
	}
	// A concurrent delivery of the same message won, or the provider message is stored outside this thread.
	existing, err := r.threadMessageID(ctx, threadID, providerMessageID)
	if err != nil && !ierr.IsNotFound(err) {
		return "", false, err
	}
	return existing, false, nil
}

// threadMessageID returns the id of the thread's email with the provider message id, or ErrNotFound.
func (r *emailLogRepository) threadMessageID(ctx context.Context, threadID, providerMessageID string) (string, error) {
	if threadID == "" || providerMessageID == "" {
		return "", ierr.NewError("no provider message").Mark(ierr.ErrNotFound)
	}
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT id FROM email_logs
		WHERE tenant_id = $1 AND environment_id = $2 AND email_thread_id = $3 AND provider_message_id = $4 LIMIT 1`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, providerMessageID)
	if err != nil {
		return "", dbError(err, "Failed to read the email thread")
	}
	return scanOneString(rows, "Failed to read the email thread")
}

// MarkMessageSent rewrites the row's kind with its direction, since the stored copy was taken for the customer's.
func (r *emailLogRepository) MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "mark_thread_message_sent", map[string]interface{}{"email_thread_id": threadID})
	defer FinishSpan(span)

	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_logs
		SET direction = $6, template_key = $7, trigger = $8, delivery_status = $9, reply_to = lower($5),
		    updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND environment_id = $2 AND email_thread_id = $3 AND provider_message_id = $4
		  AND direction = $10 AND lower(from_address) = lower($5)`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, providerMessageID, mailbox,
		types.EmailDirectionOutbound, types.EmailTemplateMailboxMessage, types.EmailTriggerExternal, types.EmailDeliveryStatusSent,
		types.EmailDirectionInbound)
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to update the email")
	}
	n, err := res.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to update the email")
	}
	SetSpanSuccess(span)
	return n > 0, nil
}

func (r *emailLogRepository) SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "supersede_mailbox_copy", map[string]interface{}{"email_thread_id": threadID})
	defer FinishSpan(span)

	if _, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_logs SET status = 'archived', provider_message_id = NULL, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND environment_id = $2 AND email_thread_id = $3 AND provider_message_id = $4
		  AND trigger IN ($5, $6) AND lower(from_address) = lower($7)`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, providerMessageID,
		types.EmailTriggerInbound, types.EmailTriggerExternal, mailbox); err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email thread")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailLogRepository) SetAnswerHeld(ctx context.Context, threadID, id string, held bool) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "set_thread_answer_held", map[string]interface{}{"email_thread_id": threadID, "held": held})
	defer FinishSpan(span)

	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_logs
		SET metadata = CASE WHEN $5 THEN coalesce(metadata, '{}'::jsonb) || jsonb_build_object($6::text, 'true')
		                    ELSE metadata - $6::text END
		WHERE tenant_id = $1 AND environment_id = $2 AND email_thread_id = $3 AND id = $4`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, id, held, domainEmailLog.MetaHeldForConsoleReply)
	if err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email")
	}
	if err := requireRowAffected(res, "Email was not found in the thread"); err != nil {
		SetSpanError(span, err)
		return err
	}
	SetSpanSuccess(span)
	return nil
}

// The console reply queries join email_threads only to tie a log to its invoice thread; they answer a question about
// email logs, so they live here.

func (r *emailLogRepository) ConsoleReplyInFlight(ctx context.Context, threadID string, window time.Duration) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "console_reply_in_flight", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM email_logs l JOIN email_threads t
			  ON t.id = $3 AND t.tenant_id = l.tenant_id AND t.environment_id = l.environment_id
			WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.entity_type = 'invoice' AND t.entity_type = 'invoice' AND l.entity_id = t.entity_id
			  AND l.template_key = 'dunning_reply' AND l.delivery_status = 'queued' AND l.status = 'published'
			  AND l.email_thread_id = $3 AND l.created_at > now() - make_interval(secs => $4)
			  AND l.metadata->>'`+domainEmailLog.MetaSendUncertain+`' IS DISTINCT FROM 'true')`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, window.Seconds())
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to check for a reply being sent")
	}
	inFlight, err := scanOneBool(rows, "Failed to check for a reply being sent")
	if err != nil {
		SetSpanError(span, err)
		return false, err
	}
	SetSpanSuccess(span)
	return inFlight, nil
}

func (r *emailLogRepository) UncertainConsoleAnswer(ctx context.Context, threadID string, window time.Duration) (string, bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "uncertain_console_answer", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT COALESCE(l.answered_email_log_id, '') FROM email_logs l JOIN email_threads t
		  ON t.id = $3 AND t.tenant_id = l.tenant_id AND t.environment_id = l.environment_id
		WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.entity_type = 'invoice' AND t.entity_type = 'invoice' AND l.entity_id = t.entity_id
		  AND l.template_key = 'dunning_reply' AND l.delivery_status = 'queued' AND l.status = 'published'
		  AND l.email_thread_id = $3 AND l.created_at > now() - make_interval(secs => $4)
		  AND l.metadata->>'`+domainEmailLog.MetaSendUncertain+`' = 'true'
		ORDER BY l.created_at DESC LIMIT 1`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, window.Seconds())
	if err != nil {
		SetSpanError(span, err)
		return "", false, dbError(err, "Failed to check for an uncertain reply")
	}
	answered, found := "", false
	err = scanRows(rows, func() error {
		found = true
		return rows.Scan(&answered)
	})
	if err != nil {
		SetSpanError(span, err)
		return "", false, dbError(err, "Failed to check for an uncertain reply")
	}
	SetSpanSuccess(span)
	return answered, found, nil
}

// ListUnrecordedThreads reads ids across tenants for a maintenance sweep, which must scope each follow-up to the
// row's tenant and environment and join the root AGENTS.md Multi-tenancy list with its caller. Served by the
// small partial index on the mark.
func (r *emailLogRepository) ListUnrecordedThreads(ctx context.Context, limit int) ([]*domainEmailLog.EmailLog, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "list_unrecorded_threads", map[string]interface{}{"limit": limit})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).EmailLog.Query().
		Where(
			func(s *sql.Selector) {
				s.Where(sql.ExprP(fmt.Sprintf("(%s ->> 'nylas_unrecorded_thread'::text) IS NOT NULL", s.C(emaillog.FieldMetadata))))
			},
			emaillog.ProviderEQ(types.EmailProviderNylas),
			emaillog.Status(string(types.StatusPublished)),
		).
		Order(ent.Asc(emaillog.FieldUpdatedAt)).
		Limit(limit).
		Select(emaillog.FieldID, emaillog.FieldTenantID, emaillog.FieldEnvironmentID).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list mailbox emails to reconcile").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEntList(rows), nil
}

// ListStalledConsoleReplies reads ids across tenants for a maintenance sweep, under the same rule as
// ListUnrecordedThreads.
func (r *emailLogRepository) ListStalledConsoleReplies(ctx context.Context, age time.Duration, limit int) ([]*domainEmailLog.EmailLog, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_log", "list_stalled_console_replies", map[string]interface{}{"limit": limit})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).EmailLog.Query().
		Where(
			emaillog.DeliveryStatus(types.EmailDeliveryStatusQueued),
			emaillog.TemplateKey(types.EmailTemplateDunningReply),
			emaillog.Status(string(types.StatusPublished)),
			func(s *sql.Selector) {
				s.Where(sql.ExprP(fmt.Sprintf("%s < now() - make_interval(secs => %f)", s.C(emaillog.FieldCreatedAt), age.Seconds())))
				s.Where(sql.ExprP(fmt.Sprintf("%s->>'%s' IS DISTINCT FROM 'true'", s.C(emaillog.FieldMetadata), domainEmailLog.MetaSendUncertain)))
			},
		).
		Order(ent.Asc(emaillog.FieldCreatedAt)).
		Limit(limit).
		Select(emaillog.FieldID, emaillog.FieldTenantID, emaillog.FieldEnvironmentID).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list stalled console replies").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainEmailLog.FromEntList(rows), nil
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
	query = query.Where(emaillog.DirectionEQ(f.GetDirection()))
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
