package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	_ "github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// conversationFixture is a tenant's mailbox in a real database, with the conversation composed from the thread and
// email log repositories as the services compose it.
type conversationFixture struct {
	ctx, other context.Context
	raw        *sql.DB
	p          *emailThreadService
	tenantID   string
	connID     string
}

func newConversationFixture(t *testing.T) *conversationFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	f := &conversationFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		p: &emailThreadService{ServiceParams{DB: db, Logger: log, EmailLogRepo: entrepo.NewEmailLogRepository(db, log), EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)}},
	}
	f.ctx = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread")
	f.other = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread_other")
	_, err := raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'AR mailbox', 'nylas', now(), now())`, f.connID, f.tenantID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_thread'`, f.tenantID)
			require.NoError(t, err)
		}
	})

	return f
}

func (f *conversationFixture) upsert(ctx context.Context, t *testing.T, invoiceID, providerThreadID string, at time.Time) string {
	t.Helper()

	id, err := f.p.upsertProviderThread(ctx, &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
		ConnectionID: lo.ToPtr(f.connID), Provider: types.EmailProviderNylas, ProviderThreadID: providerThreadID,
		Subject: lo.ToPtr("Invoice INV-1"), ThreadStatus: types.EmailThreadStatusOpen, BaseModel: types.BaseModel{CreatedAt: at},
	})
	require.NoError(t, err)

	return id
}

func (f *conversationFixture) threadStatus(t *testing.T, threadID string) types.EmailThreadStatus {
	t.Helper()

	var status types.EmailThreadStatus
	require.NoError(t, f.raw.QueryRow(`SELECT thread_status FROM email_threads WHERE id = $1`, threadID).Scan(&status))

	return status
}

// threadMessage is a provider message of the thread as the webhook stores it: the customer's, or the mailbox's when
// outbound.
func threadMessage(ctx context.Context, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) *emaillog.EmailLog {
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_thread", CustomerID: "cust_1",
		TemplateKey: types.EmailTemplateCustomerReply, Trigger: types.EmailTriggerInbound, Direction: types.EmailDirectionInbound,
		FromAddress: "ap@acme.test", ReplyTo: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, Subject: "Re: Invoice INV-1",
		Provider: types.EmailProviderNylas, ProviderMessageID: &providerID, DeliveryStatus: types.EmailDeliveryStatusReceived,
		SentAt: &sentAt, EmailThreadID: &threadID, Metadata: types.Metadata{},
	}
	if direction == types.EmailDirectionOutbound {
		e.TemplateKey, e.Trigger, e.Direction = types.EmailTemplateMailboxMessage, types.EmailTriggerExternal, types.EmailDirectionOutbound
		e.DeliveryStatus, e.ReplyTo = types.EmailDeliveryStatusSent, "ar@flex.test"
	}

	return e
}

func (f *conversationFixture) record(t *testing.T, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) string {
	t.Helper()

	id, _, err := f.p.recordThreadMessage(f.ctx, threadMessage(f.ctx, threadID, providerID, direction, sentAt))
	require.NoError(t, err)

	return id
}

func (f *conversationFixture) replyState(t *testing.T, threadID string) (bool, *time.Time) {
	t.Helper()

	var (
		awaiting bool
		at       sql.NullTime
	)
	require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply, last_reply_at FROM email_threads WHERE id = $1`, threadID).Scan(&awaiting, &at))

	if !at.Valid {
		return awaiting, nil
	}

	return awaiting, &at.Time
}

// A second send into the same provider thread reuses its thread and leaves the row untouched, so the reply state
// stays; the same provider message is stored once, whatever direction a later copy claims.
func TestConversationUpsertAndRecordAreIdempotent(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)

	first := f.upsert(f.ctx, t, "inv_thread", "pthread-1", base)
	_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = true WHERE id = $1`, first)
	require.NoError(t, err)

	readUpdatedAt := func() time.Time {
		var updatedAt time.Time
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, first).Scan(&updatedAt))

		return updatedAt
	}
	before := readUpdatedAt()
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(-time.Hour)))
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(time.Hour)))
	require.True(t, readUpdatedAt().Equal(before), "a send leaves the thread row untouched")
	replied, _ := f.replyState(t, first)
	require.True(t, replied, "a send does not answer the customer")

	row := threadMessage(f.ctx, first, "msg-1", types.EmailDirectionInbound, base)
	row.FromName, row.Attachments = lo.ToPtr("Acme AP"), []string{"INV-1.pdf"}
	msg, recorded, err := f.p.recordThreadMessage(f.ctx, row)
	require.NoError(t, err)
	require.True(t, recorded)

	for _, direction := range []types.EmailDirection{types.EmailDirectionInbound, types.EmailDirectionOutbound} {
		dup, recorded, err := f.p.recordThreadMessage(f.ctx, threadMessage(f.ctx, first, "msg-1", direction, base))
		require.NoError(t, err)
		require.False(t, recorded, direction)
		require.Equal(t, msg, dup, direction)
	}

	threads, err := f.p.listThreadsOfInvoices(f.ctx, []string{"inv_thread"})
	require.NoError(t, err)
	require.Len(t, threads, 1)
	messages, err := f.p.EmailLogRepo.List(f.ctx, threadLogFilter(threads[0].ID))
	require.NoError(t, err)
	require.Len(t, messages, 1, "the copies were not stored")
	listed := messages[0]
	require.Equal(t, msg, listed.ID, "listed by its email log id")
	require.Equal(t, types.EmailDirectionInbound, listed.Direction)
	require.Equal(t, "Acme AP", lo.FromPtr(listed.FromName))
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, lo.FromPtr(listed.SentAt).Equal(base))

	threads, err = f.p.listThreadsOfInvoices(f.other, []string{"inv_thread"})
	require.NoError(t, err)
	require.Empty(t, threads, "another environment sees none of the tenant's threads")
}

// Closing an invoice's threads closes each of them in its environment only; a later message in a closed thread does not
// reopen it.
func TestConversationCloseInvoiceThreadsClosesOnlyThatInvoice(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)
	first := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base)
	second := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-2", base)
	other := f.upsert(f.ctx, t, "inv_owed", "pthread-owed", base)
	otherEnv := f.upsert(f.other, t, "inv_paid", "pthread-paid-1", base)

	require.NoError(t, f.p.DB.WithTx(f.ctx, func(txCtx context.Context) error {
		return f.p.CloseInvoiceThreads(txCtx, "inv_paid")
	}))
	require.NoError(t, f.p.CloseInvoiceThreads(f.ctx, "inv_paid"), "closing again is a no-op")

	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, second))
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, other), "another invoice's thread stays open")
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, otherEnv), "another environment's thread stays open")

	require.Equal(t, first, f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base.Add(time.Hour)))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first), "a later message does not reopen it")
}

// A merchant follow-up before the customer has written is no exchange: the invoice is neither awaiting nor answered
// until the customer writes.
func TestConversationMerchantFollowUpAloneIsNoExchange(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-follow-up", noon)
	f.record(t, threadID, "msg-follow-up", types.EmailDirectionOutbound, noon.Add(time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at := f.replyState(t, threadID)
	require.False(t, awaiting)
	require.Nil(t, at, "a follow-up alone is not a customer reply")

	f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon.Add(2*time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at = f.replyState(t, threadID)
	require.True(t, awaiting, "the customer's message after the follow-up awaits an answer")
	require.True(t, lo.FromPtr(at).Equal(noon.Add(2*time.Minute)))
}

// A removed mailbox's copies of its own messages still are not customer replies: its address is read from the
// archived connection.
func TestConversationRemovedMailboxCopiesAreNotCustomerReplies(t *testing.T) {
	f := newConversationFixture(t)
	f.p.ConnectionRepo = entrepo.NewConnectionRepository(f.p.DB, f.p.Logger, nil)
	_, err := f.raw.Exec(`UPDATE connections SET metadata = '{"email_address":"ar@flex.test"}', status = 'archived' WHERE id = $1`, f.connID)
	require.NoError(t, err)

	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-removed", noon)
	customer := f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon)
	copyRow := threadMessage(f.ctx, threadID, "msg-copy", types.EmailDirectionInbound, noon.Add(time.Minute))
	copyRow.FromAddress = "AR@flex.test"
	_, _, err = f.p.recordThreadMessage(f.ctx, copyRow)
	require.NoError(t, err)

	threads, err := f.p.listThreadsOfInvoices(f.ctx, []string{"inv_thread"})
	require.NoError(t, err)
	replies, err := f.p.listCustomerReplies(f.ctx, threads)
	require.NoError(t, err)
	require.Equal(t, []string{customer}, lo.Map(replies, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
}

func TestConversationReplyStateConvergesWhateverTheArrivalOrder(t *testing.T) {
	noon := time.Now().UTC().Truncate(time.Hour)
	orders := [][]string{
		{"first", "late", "answer", "old", "claim"},
		{"claim", "old", "answer", "late", "first"},
		{"first", "answer", "claim", "late", "old"},
		{"late", "first", "claim", "old", "answer"},
	}

	for _, answered := range []bool{true, false} {
		f := newConversationFixture(t)

		for i, order := range orders {
			name := fmt.Sprintf("answered %v, order %v", answered, order)
			threadID := f.upsert(f.ctx, t, "inv_thread", fmt.Sprintf("pthread-order-%d", i), noon)
			rows := map[string]*emaillog.EmailLog{
				"first":  threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon),
				"late":   threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(time.Minute)),
				"answer": threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionOutbound, noon.Add(2*time.Minute)),
				"old":    threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(-time.Hour)),
				"claim":  threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(5*time.Minute)),
			}
			rows["claim"].FromAddress = "AR@flex.test"

			for _, key := range order {
				if key == "answer" && !answered {
					continue
				}

				_, recorded, err := f.p.recordThreadMessage(f.ctx, rows[key])
				require.NoError(t, err, name)
				require.True(t, recorded, name)
				require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"), name)
			}

			awaiting, at := f.replyState(t, threadID)
			require.Equal(t, !answered, awaiting, name)

			require.True(t, lo.FromPtr(at).Equal(noon.Add(time.Minute)), "%s: a message claiming the mailbox is not a customer reply, got %v", name, at)
		}

		threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-order-0", noon)
		_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = $2 WHERE id = $1`, threadID, answered)
		require.NoError(t, err)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(f.other, threadID, "ar@flex.test")))
		awaiting, _ := f.replyState(t, threadID)
		require.Equal(t, answered, awaiting, "another environment cannot change the thread")
	}
}

func TestConversationWritesByIDReportAMissingRow(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-missing", noon)
	f.record(t, threadID, "msg-missing", types.EmailDirectionInbound, noon)
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))

	readUpdatedAt := func() time.Time {
		var updatedAt time.Time
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, threadID).Scan(&updatedAt))

		return updatedAt
	}
	before := readUpdatedAt()

	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"), "an unchanged state is not an error")
	require.True(t, readUpdatedAt().Equal(before), "an unchanged state is not written")

	for name, ctx := range map[string]context.Context{"missing": f.ctx, "other environment": f.other} {
		id := lo.Ternary(name == "missing", "thread_missing", threadID)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(ctx, id, "ar@flex.test")), name)
	}
}

// realPostgres opens the migrated database named by FLEXPRICE_TEST_POSTGRES_* (the defaults match the repository's
// other real-database tests). It skips only when none of those is set, so CI without a database is unaffected; a run
// that names a database fails when it is unreachable or unmigrated. Test-only variables, so a shell holding the
// service's own FLEXPRICE_POSTGRES_* settings never points these writes at that database.
func realPostgres(t *testing.T) (*sql.DB, postgres.IClient, *logger.Logger) {
	t.Helper()

	optedIn := false
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			optedIn = true
			return v
		}

		return def
	}
	dsn := "host=" + env("FLEXPRICE_TEST_POSTGRES_HOST", "localhost") + " port=" + env("FLEXPRICE_TEST_POSTGRES_PORT", "55432") +
		" user=" + env("FLEXPRICE_TEST_POSTGRES_USER", "flexprice") + " password=" + env("FLEXPRICE_TEST_POSTGRES_PASSWORD", "flexprice123") +
		" dbname=" + env("FLEXPRICE_TEST_POSTGRES_DBNAME", "flexprice") + " sslmode=" + env("FLEXPRICE_TEST_POSTGRES_SSLMODE", "disable")

	if !optedIn {
		t.Skip("skipping: set FLEXPRICE_TEST_POSTGRES_* to run against a real Postgres test database")
	}

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))

	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, db.Ping(), "the named test database is unreachable")

	var one sql.NullString
	if err := db.QueryRow(`SELECT email_thread_id FROM email_logs LIMIT 1`).Scan(&one); err != nil && err != sql.ErrNoRows {
		require.NoError(t, err, "the named test database has no dunning email tables")
	}

	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)

	return db, postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil), log
}

// A reply whose recording transaction began before the reminder was approved, and so reached the invoice's lock only
// after it, still stops the reminder: its recorded time is taken once the lock is held, not when the transaction began.
func TestCustomerReplyRecordedAfterTheApprovalStopsTheReminder(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := &emailThreadService{ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log), EmailLogRepo: entrepo.NewEmailLogRepository(db, log)}}
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_lockwait")
	threadID, invoiceID := types.GenerateUUIDWithPrefix("thr"), types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
		VALUES ($1, $2, 'env_lockwait', 'invoice', $3, 'nylas', $1, now(), now())`, threadID, tenantID, invoiceID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_logs", "email_threads"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_lockwait'`, tenantID)
			require.NoError(t, err)
		}
	})

	var approvedAt time.Time

	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := db.Writer(txCtx).ExecContext(txCtx, `SELECT 1`); err != nil { // the reply's transaction has begun
			return err
		}
		// The reminder is approved on another connection, by the database's clock, before the reply takes the lock.
		if err := raw.QueryRow(`SELECT clock_timestamp()`).Scan(&approvedAt); err != nil {
			return err
		}

		if err := p.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		if _, _, err := p.recordThreadMessage(txCtx, customerMessage(txCtx, threadID, invoiceID, "msg-"+threadID, approvedAt)); err != nil {
			return err
		}

		return p.recomputeReplyState(txCtx, threadID, "ar@flex.test")
	}))

	var replied bool

	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		replied, err = p.AwaitingReplySince(txCtx, invoiceID, approvedAt)
		return err
	}))
	require.True(t, replied, "the reply reached the invoice after the approval, though its transaction began before it")
}

// A thread first recorded while a settlement holds the invoice cannot read the invoice as still owed: it waits for
// the settlement (here, until its lock timeout), and once the payment commits it records the thread closed.
func TestThreadRecordedDuringASettlementWaitsForIt(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := &emailThreadService{ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log), InvoiceRepo: entrepo.NewInvoiceRepository(db, log)}}
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_settle"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	invoiceID := types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		currency, amount_due, amount_paid, amount_remaining, subtotal, total, adjustment_amount, refunded_amount, total_tax, total_discount,
		total_prepaid_credits_applied, invoice_status, payment_status)
		VALUES ($1, $2, $3, 'published', now(), now(), 'cust_1', 'ONE_OFF', 'usd', 100, 0, 100, 100, 100, 0, 0, 0, 0, 0, 'FINALIZED', 'PENDING')`,
		invoiceID, tenantID, envID)
	require.NoError(t, err)

	connID := types.GenerateUUIDWithPrefix("conn")
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', '{}', now(), now())`, connID, tenantID, envID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoices", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
			require.NoError(t, err)
		}
	})

	record := func(lockTimeout string) error {
		return db.WithTx(ctx, func(txCtx context.Context) error {
			if err := p.lockInvoiceConversation(txCtx, invoiceID); err != nil {
				return err
			}
			// Set after the conversation lock, which sets its own lock_timeout.
			if _, err := db.Writer(txCtx).ExecContext(txCtx, `SET LOCAL lock_timeout = '`+lockTimeout+`'`); err != nil {
				return err
			}

			_, err := p.recordInvoiceThread(txCtx, &emailthread.EmailThread{
				ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice,
				EntityID: invoiceID, ConnectionID: &connID, Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-" + invoiceID,
			})

			return err
		})
	}

	// The settlement has updated the invoice and not committed yet; its thread closure runs before the commit.
	settlement, err := raw.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = settlement.Rollback() }) // runs before the deletes, which would wait on its lock

	_, err = settlement.Exec(`UPDATE invoices SET payment_status = 'SUCCEEDED', amount_remaining = 0, amount_paid = 100
		WHERE id = $1 AND tenant_id = $2`, invoiceID, tenantID)
	require.NoError(t, err)
	require.Error(t, record("200ms"), "the thread waits for the settlement instead of reading the invoice as owed")
	require.NoError(t, settlement.Commit())

	require.NoError(t, record("5s"))

	var status string
	require.NoError(t, raw.QueryRow(`SELECT thread_status FROM email_threads WHERE tenant_id = $1 AND entity_id = $2`, tenantID, invoiceID).Scan(&status))
	require.Equal(t, string(types.EmailThreadStatusClosed), status)
}

// A customer message is stored once per thread: a second delivery to the same thread is dropped. Provider message ids
// are unique across email_logs, so a copy in another tenant's thread is ignored without touching the first.
func TestCustomerMessageIsStoredOncePerThread(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := &emailThreadService{ServiceParams{EmailLogRepo: entrepo.NewEmailLogRepository(db, log)}}
	providerMessageID := types.GenerateUUIDWithPrefix("msg")
	record := func(tenantID string) (string, bool, bool) {
		ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_unique")
		threadID := types.GenerateUUIDWithPrefix("thr")
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
			VALUES ($1, $2, 'env_unique', 'invoice', 'inv_1', 'nylas', 'pthread-shared', now(), now())`, threadID, tenantID)
		require.NoError(t, err)
		t.Cleanup(func() {
			for _, table := range []string{"email_logs", "email_threads"} {
				_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_unique'`, tenantID)
				require.NoError(t, err)
			}
		})

		sentAt := time.Now()
		id, first, err := p.recordThreadMessage(ctx, customerMessage(ctx, threadID, "inv_1", providerMessageID, sentAt))
		require.NoError(t, err)
		againID, again, err := p.recordThreadMessage(ctx, customerMessage(ctx, threadID, "inv_1", providerMessageID, sentAt))
		require.NoError(t, err)
		require.Equal(t, id, againID, "the second delivery resolves to the stored row")

		return id, first, again
	}
	id, first, again := record(types.GenerateUUIDWithPrefix("tenant"))
	require.True(t, first)
	require.NotEmpty(t, id)
	require.False(t, again, "a second delivery to the same thread is dropped")

	var stored int
	require.NoError(t, raw.QueryRow(`SELECT count(*) FROM email_logs WHERE provider_message_id = $1`, providerMessageID).Scan(&stored))
	require.Equal(t, 1, stored)

	id, first, _ = record(types.GenerateUUIDWithPrefix("tenant"))
	require.False(t, first, "another tenant's copy is not stored")
	require.Empty(t, id, "and is reported as stored outside its thread")
}

// customerMessage is a customer's message in the thread, as the webhook stores it.
func customerMessage(ctx context.Context, threadID, invoiceID, providerMessageID string, sentAt time.Time) *emaillog.EmailLog {
	return &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID, CustomerID: "cust_1",
		TemplateKey: types.EmailTemplateCustomerReply, Trigger: types.EmailTriggerInbound, Direction: types.EmailDirectionInbound,
		FromAddress: "ap@acme.test", ReplyTo: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, Subject: "Re: Invoice",
		Provider: types.EmailProviderNylas, ProviderMessageID: &providerMessageID, DeliveryStatus: types.EmailDeliveryStatusReceived,
		SentAt: &sentAt, EmailThreadID: &threadID, Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
	}
}

// recoveryFixture is a tenant with one connected mailbox in a real database, and a fake Nylas that serves the
// mailbox's sent message.
type recoveryFixture struct {
	raw      *sql.DB
	svc      *emailThreadService
	tenantID string
	connID   string
	// thread is what the fake Nylas lists for a provider thread; listFails makes the list call fail.
	thread    []nylas.Message
	listFails bool
	// pages, when set, is the thread served a page at a time; tokens records each page token asked for.
	pages  [][]nylas.Message
	tokens []string
	// revokes counts the grant revocations Nylas received.
	revokes int
	engine  ServiceParams
	client  nylas.Client
}

const (
	recoveryEnv   = "env_recover"
	recoveryGrant = "grant-recover"
)

// mailboxes is the fixture's mailbox service reading connections from repo.
func (f *recoveryFixture) mailboxes(repo connection.Repository) MailboxService {
	params := f.engine
	params.ConnectionRepo = repo

	return NewMailboxService(params)
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	f := &recoveryFixture{raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/grants/" + recoveryGrant + "/messages/msg-out":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nylas.Message{
				ID: "msg-out", GrantID: recoveryGrant, ThreadID: "pthread-lost", Subject: "Invoice INV-1 is past due",
				From: []nylas.Address{{Email: "ar@flex.test"}}, To: []nylas.Address{{Email: "ap@acme.test"}},
				Body: "Please let us know when to expect payment.", Date: time.Now().Add(-time.Hour).Unix(),
			}})
		case "/v3/grants/" + recoveryGrant + "/messages":
			if f.listFails {
				http.Error(w, `{"error":{"type":"internal","message":"down"}}`, http.StatusInternalServerError)
				return
			}

			if f.pages == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": f.thread})
				return
			}

			token := r.URL.Query().Get("page_token")
			f.tokens = append(f.tokens, token)

			page := 0
			if token != "" {
				page, _ = strconv.Atoi(strings.TrimPrefix(token, "p"))
			}

			next := ""
			if page+1 < len(f.pages) {
				next = "p" + strconv.Itoa(page+1)
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": f.pages[page], "next_cursor": next})
		case "/v3/connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"grant_id": recoveryGrant})
		case "/v3/grants/" + recoveryGrant:
			if r.Method == http.MethodDelete {
				f.revokes++
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"email": "ar@flex.test", "name": "AR"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Configuration{}
	cfg.Secrets.EncryptionKey = "recovery-test-key"
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.BaseURL = "key", srv.URL
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)
	encGrant, err := enc.Encrypt(recoveryGrant)
	require.NoError(t, err)
	// The mailbox as the services load it, and its row in the database for the tests' own queries.
	conns := testutil.NewInMemoryConnectionStore()
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.NoError(t, conns.Create(tenantCtx, &connection.Connection{
		ID: f.connID, Name: "AR mailbox", ProviderType: types.SecretProviderNylas, EnvironmentID: recoveryEnv,
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encGrant}},
		Metadata: map[string]interface{}{
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected), "grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test",
		},
		BaseModel: types.GetDefaultBaseModel(tenantCtx),
	}))

	invoices := testutil.NewInMemoryInvoiceStore()
	require.NoError(t, invoices.Create(tenantCtx, &invoice.Invoice{ID: "inv_recover", CustomerID: "cust_1", BaseModel: types.GetDefaultBaseModel(tenantCtx)}))
	f.client = testNylasClient(t, srv.URL)
	f.engine = ServiceParams{
		DB:                db,
		Logger:            log,
		Config:            cfg,
		EncryptionService: enc,
		ConnectionRepo:    conns,
		EmailLogRepo:      entrepo.NewEmailLogRepository(db, log),
		EmailThreadRepo:   entrepo.NewEmailThreadRepository(db, log),
		InvoiceRepo:       invoices,
		SettingsRepo:      testutil.NewInMemorySettingsStore(),
		NylasClient:       f.client,
	}
	f.svc = &emailThreadService{ServiceParams: f.engine}
	meta, err := json.Marshal(map[string]string{"grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test"})
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', $4, now(), now())`, f.connID, f.tenantID, recoveryEnv, string(meta))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, f.tenantID, recoveryEnv)
			require.NoError(t, err)
		}
	})

	return f
}

// Keys emailLog stores in their columns rather than in the metadata.
const (
	pendingThreadColumn = "pending_provider_thread_id"
	nextAttemptColumn   = "next_attempt_at"
)

// emailLog inserts a mailbox email of the fixture's mailbox with the given status and extra metadata.
func (f *recoveryFixture) emailLog(t *testing.T, status types.EmailDeliveryStatus, extra map[string]string) string {
	t.Helper()

	id := types.GenerateUUIDWithPrefix("elog")

	meta := map[string]string{}
	for k, v := range extra {
		meta[k] = v
	}

	pending, nextAttempt := meta[pendingThreadColumn], meta[nextAttemptColumn]
	delete(meta, pendingThreadColumn)
	delete(meta, nextAttemptColumn)
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, sent_at, metadata, connection_id,
		pending_provider_thread_id, next_attempt_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'invoice_payment_reminder', 'manual',
		'ar@flex.test', 'ar@flex.test', '["ap@acme.test"]', 'Invoice INV-1 is past due', 'nylas', 'msg-out', $4, now() - interval '1 hour', $5, $6,
		NULLIF($7, ''), NULLIF($8, '')::timestamptz, now(), now())`,
		id, f.tenantID, recoveryEnv, string(status), string(raw), f.connID, pending, nextAttempt)
	require.NoError(t, err)

	return id
}

func (f *recoveryFixture) reply(threadID string) *nylas.Message {
	return &nylas.Message{
		ID: types.GenerateUUIDWithPrefix("msg"), GrantID: recoveryGrant, ThreadID: threadID, Subject: "Re: Invoice INV-1 is past due",
		From: []nylas.Address{{Email: "ap@acme.test"}}, To: []nylas.Address{{Email: "ar@flex.test"}},
		Body: "We will pay on Friday.", Date: time.Now().Unix(),
	}
}

// A reply to a sent mailbox email whose thread could not be recorded records the thread, the sent email and the
// reply, and pauses the case, so the customer's answer is not lost.
func TestReplyToASentEmailWithoutARecordedThreadRecordsTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{
		pendingThreadColumn: "pthread-lost", emaillog.MetaReminderBody: "Hi Acme, please pay INV-1.",
	})

	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var directions []string

	rows, err := f.raw.Query(`SELECT m.direction FROM email_logs m JOIN email_threads t ON t.id = m.email_thread_id
		WHERE t.tenant_id = $1 AND t.provider_thread_id = 'pthread-lost' AND m.sent_at IS NOT NULL ORDER BY m.sent_at`, f.tenantID)
	require.NoError(t, err)

	for rows.Next() {
		var d string
		require.NoError(t, rows.Scan(&d))
		directions = append(directions, d)
	}

	require.NoError(t, rows.Err())
	require.Equal(t, []string{"outbound", "inbound"}, directions, "the sent email, then the customer's reply")

	var sentText string
	require.NoError(t, f.raw.QueryRow(`SELECT m.body_text FROM email_logs m WHERE m.tenant_id = $1 AND m.direction = 'outbound'`,
		f.tenantID).Scan(&sentText))
	require.Equal(t, "Hi Acme, please pay INV-1.", sentText, "the approved text, as a normal send records it")

	var mark, threadID sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, email_thread_id FROM email_logs WHERE id = $1`,
		logID).Scan(&mark, &threadID))
	require.False(t, mark.Valid, "recovered once; later messages match the thread directly")
	require.True(t, threadID.Valid)

	var replied bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
		f.tenantID).Scan(&replied))
	require.True(t, replied, "the reply puts the invoice in Replies")

	// A second message in the thread matches it without another recovery.
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&n))
	require.Equal(t, 1, n)

	var providerThreadID, connID string
	require.NoError(t, f.raw.QueryRow(`SELECT provider_thread_id, connection_id FROM email_threads WHERE id = $1`,
		threadID.String).Scan(&providerThreadID, &connID))
	require.Equal(t, "pthread-lost", providerThreadID, "the recorded thread keeps its provider thread")
	require.Equal(t, f.connID, connID)
}

// A message in an unknown thread while a send from the same mailbox may be out and is not recorded is redelivered by
// Nylas, however long ago the key was first used; once Nylas rate-limits the send (the stamp is cleared) or the send
// is recorded, such messages are ignored again.
func TestMessageInAnUnknownThreadWaitsOnlyForASendThatMayBeOut(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false), "unrelated mail is ignored")

	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{
		types.EmailMetaKeyFirstUsed: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
		// An earlier 429 left its wait behind; this retry stamped a new key, so it may be out.
		nextAttemptColumn: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
	})
	err := f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false)
	require.True(t, ierr.IsServiceUnavailable(err), "asks Nylas to deliver it again: %v", err)

	// Rate-limited: Nylas did not take it, and the stamp is cleared for the next key.
	_, err = f.raw.Exec(`UPDATE email_logs SET metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '""') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))

	// Recorded: the email is sent and no longer holds anything back.
	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'sent', metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '"2026-01-01T00:00:00Z"') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))
}

// The send commits between the first thread lookup and the snapshot: the snapshot sees its thread, so the reply is
// matched to it rather than acknowledged unrecorded.
func TestReplyMatchesAThreadRecordedAfterTheFirstLookup(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	match, err := f.svc.findNylasThread(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.Nil(t, match, "not recorded yet when the webhook first looks")

	// The send's recording commits now.
	_, err = f.raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, connection_id, provider,
		provider_thread_id, created_at, updated_at) VALUES ($1, $2, $3, 'invoice', 'inv_late', $4, 'nylas', 'pthread-late', now(), now())`, types.GenerateUUIDWithPrefix("ethr"), f.tenantID, recoveryEnv, f.connID)
	require.NoError(t, err)

	match, err = f.svc.matchUnrecordedSend(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.NotNil(t, match, "the snapshot sees the thread the send just recorded")
	require.Equal(t, f.connID, match.ConnectionID)
}

// recordedSend records a mailbox send as the email engine does (its side is TestMailboxSendOpensTheInvoiceThreadAsWritten
// and its neighbours).
func (f *recoveryFixture) recordedSend(ctx context.Context, t *testing.T, logID string, res emailtypes.SendResult, resumed bool, bodyText string, attachments []string) {
	t.Helper()

	p := f.engine
	require.NoError(t, p.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := p.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		b := emaillog.NewEmailLogBuilder(cur).
			WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(time.Now()).
			WithDeliveryStatus(types.EmailDeliveryStatusSent).
			WithThreadMessage("", bodyText, attachments)
		if resumed {
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}

		return NewEmailThreadService(p).RecordMailboxSend(txCtx, b.Build(), res.ProviderThreadID)
	}))
}

// A send recorded only on a later attempt is marked with its sent status, and its thread is read from the mailbox
// until that succeeds: a failed read is retried by the dispatcher, and a reply Nylas stopped redelivering while the
// send was unrecorded is still recorded and pauses the case.
func TestResumedMailboxSendKeepsReadingItsThreadUntilItSucceeds(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}, true, "", nil)

	mark := func() string {
		var m sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&m))

		return m.String
	}
	require.Equal(t, "pthread-lost", mark(), "marked with the sent status")

	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	f.listFails = true
	f.svc.ReconcileMarkedMailboxEmails(ctx)
	require.Equal(t, "pthread-lost", mark(), "a failed read keeps the mark for the next run")

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "the failure is noted, which moves the email behind the others waiting")

	f.listFails = false
	f.svc.ReconcileMarkedMailboxEmails(ctx)
	require.Empty(t, mark(), "cleared once the thread is read")

	var inbound int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&inbound))
	require.Equal(t, 1, inbound, "the reply in the mailbox is recorded")

	var paused bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&paused))
	require.True(t, paused)
}

// A reconcile that failed because the run's budget ran out still sends its email behind the others waiting, so it
// cannot take every later run's budget again.
func TestReconcileFailedAtTheBudgetStillMovesBehindTheOthers(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	budget, cancel := context.WithCancel(types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv))
	cancel()

	f.svc.afterFailedReconcile(budget, logID)

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "noted though the run's context is done")
}

// A reminder sent from the mailbox shows in its thread as the person wrote it, with the files it carried; the layout
// around the text stays only in the stored HTML.
func TestMailboxReminderShowsInItsThreadAsWritten(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{emaillog.MetaReminderBody: "Hi Acme,\n\nPlease pay INV-1."})
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-1"}, false,
		"Hi Acme,\n\nPlease pay INV-1.", []string{"INV-1.pdf"})
	threads, err := f.svc.listThreadsOfInvoices(ctx, []string{"inv_recover"})
	require.NoError(t, err)
	require.Len(t, threads, 1)
	filter := threadLogFilter(threads[0].ID)
	filter.AnyStatus, filter.SentOnly = false, true
	messages, err := f.svc.EmailLogRepo.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	msg := messages[0]
	require.Equal(t, "Hi Acme,\n\nPlease pay INV-1.", lo.FromPtr(msg.BodyText), "the text written, without the email's layout")
	require.Equal(t, []string{"INV-1.pdf"}, msg.Attachments)
}

// A thread longer than one run's pages is recorded across runs: each run resumes from the saved page, and the mark
// stays until the last page is recorded, so no reply past the first run is lost.
func TestReconcileReadsALongThreadAcrossRuns(t *testing.T) {
	f := newRecoveryFixture(t)

	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	for range mailboxReconcilePages + 1 {
		f.pages = append(f.pages, []nylas.Message{*f.reply("pthread-lost")})
	}

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	mark := func() (sql.NullString, sql.NullString) {
		var thread, cursor sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, pending_provider_thread_cursor FROM email_logs WHERE id = $1`,
			logID).Scan(&thread, &cursor))

		return thread, cursor
	}
	inbound := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&n))

		return n
	}

	require.NoError(t, f.svc.ReconcileMailboxThread(ctx, logID))

	thread, cursor := mark()
	require.True(t, thread.Valid, "the last page is unread, so the email stays marked")
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), cursor.String, "the page to resume from")
	require.Equal(t, mailboxReconcilePages, inbound())

	require.NoError(t, f.svc.ReconcileMailboxThread(ctx, logID))
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), f.tokens[len(f.tokens)-1], "the second run starts at the saved page")
	require.Len(t, f.tokens, mailboxReconcilePages+1, "no page is read twice")

	thread, cursor = mark()
	require.False(t, thread.Valid, "cleared once the whole thread is recorded")
	require.False(t, cursor.Valid)
	require.Equal(t, mailboxReconcilePages+1, inbound())
}

// A reply dated in the future by its sender is ordered at the time it arrives, so the merchant's later answer still
// moves the thread out of Replies.
func TestReplyDatedInTheFutureDoesNotPinTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})

	ctx := context.Background()
	replied := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
			f.tenantID).Scan(&r))

		return r
	}

	future := f.reply("pthread-lost")
	future.Date = time.Now().AddDate(1, 0, 0).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, future, false, false))
	require.True(t, replied())

	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Folders, answer.Body = []string{"SENT"}, "Thanks, noted."
	// Dated a second ahead, so it is also taken at its recording time: after the clamped reply, not before it.
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, replied(), "the merchant's answer clears the reply despite the earlier future date")
}

// A reminder's copy from the mailbox, recorded before the send itself, answers the customer only until the send
// replaces it: a reminder is not the merchant's answer, so the thread goes back to awaiting one.
func TestReminderRecordedAfterItsMailboxCopyKeepsTheThreadAwaiting(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	awaiting := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
	require.True(t, awaiting())

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	_, err := f.raw.Exec(`UPDATE email_logs SET provider_message_id = NULL WHERE tenant_id = $1`, f.tenantID)
	require.NoError(t, err)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	copyOf := f.reply("pthread-lost")
	copyOf.ID = "msg-reminder"
	copyOf.From, copyOf.To, copyOf.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	copyOf.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), copyOf, false, false))
	require.False(t, awaiting(), "the copy alone reads as a mailbox answer")

	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-reminder", ProviderThreadID: "pthread-lost"}, false, "", nil)
	require.True(t, awaiting(), "the reminder replacing its copy leaves the customer's message unanswered")
}

// messageID is the email log id of the provider message in the thread.
func (f *recoveryFixture) messageID(t *testing.T, threadID, providerMessageID string) string {
	t.Helper()

	var id string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_logs WHERE email_thread_id = $1 AND provider_message_id = $2`,
		threadID, providerMessageID).Scan(&id))

	return id
}

func (f *recoveryFixture) threadState(t *testing.T) (string, func() bool) {
	t.Helper()

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	return threadID, func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
}

// The thread keeps its customer reply count and latest reply time, which the board reads: the merchant's answers and
// a copy claiming the mailbox outside Sent are not the customer's.
func TestThreadCountsTheCustomersReplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	first := f.reply("pthread-lost")
	first.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, first, false, false))
	threadID, _ := f.threadState(t)
	counts := func() (int, time.Time) {
		var (
			n  int
			at time.Time
		)
		require.NoError(t, f.raw.QueryRow(`SELECT reply_count, last_reply_at FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3`,
			threadID, f.tenantID, recoveryEnv).Scan(&n, &at))

		return n, at
	}
	n, at := counts()
	require.Equal(t, 1, n)
	require.WithinDuration(t, time.Unix(first.Date, 0), at, time.Second)

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	claim := f.reply("pthread-lost")
	claim.From = []nylas.Address{{Email: "ar@flex.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))

	n, _ = counts()
	require.Equal(t, 1, n, "neither the answer nor the claim is the customer's")

	second := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(ctx, second, false, false))

	n, at = counts()
	require.Equal(t, 2, n)
	require.WithinDuration(t, time.Unix(second.Date, 0), at, time.Second)
}

// The reminder worker counts the same replies intake does: a message claiming the mailbox as sender, not confirmed
// in Sent, does not stop a reminder approved while the invoice was in Replies.
func TestMessageClaimingTheMailboxDoesNotStopAnApprovedReminder(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	require.True(t, replied())

	var (
		invoiceID  string
		approvedAt time.Time
	)
	require.NoError(t, f.raw.QueryRow(`SELECT entity_id, clock_timestamp() FROM email_threads WHERE id = $1`, threadID).Scan(&invoiceID, &approvedAt))

	claim := f.reply("pthread-lost")
	claim.From, claim.To = []nylas.Address{{Email: "AR@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	got, err := f.svc.AwaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.False(t, got, "not a reply at intake, so not one here")

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	got, err = f.svc.AwaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.True(t, got, "the customer wrote after the approval")
}

// A merchant answering as a send-as alias is the merchant: the provider's Sent folder, not the From address, decides.
// Updates are ignored until the alias's message reaches Sent, then it answers the customer like the mailbox's own.
func TestAnswerSentAsAMailboxAliasAnswersTheCustomer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	_, replied := f.threadState(t)
	require.True(t, replied())

	alias := f.reply("pthread-lost")
	alias.From, alias.To = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	alias.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true), "an update outside Sent is ignored")
	require.True(t, replied())

	alias.Folders = []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true))
	require.False(t, replied(), "filed in Sent, the alias's message answers the customer")

	later := f.reply("pthread-lost")
	later.Date = time.Now().Add(2 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, later, false, false))
	require.True(t, replied())

	sent := f.reply("pthread-lost")
	sent.From, sent.To, sent.Folders = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	sent.Date = time.Now().Add(3 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, sent, false, false))
	require.False(t, replied(), "created in Sent, the alias's message answers the customer")
}

// The locked send reads the live mailbox: it holds only while published with the grant the send uses.
func TestConnectionHoldsGrantOnlyWhilePublishedWithIt(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, nil))
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	hash := f.svc.EncryptionService.Hash(recoveryGrant)
	holds := func(h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			held, err := mailboxes.holdsGrant(txCtx, f.connID, h, false)
			got = held != nil

			return err
		}))

		return got
	}
	require.True(t, holds(hash))
	require.False(t, holds(f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")

	// While a send holds the lock, another send goes ahead, and a change to the mailbox waits for both.
	wait := mailboxLockWait
	mailboxLockWait = 200 * time.Millisecond

	t.Cleanup(func() { mailboxLockWait = wait })

	other := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv) // its own transaction
	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := mailboxes.holdsGrant(txCtx, f.connID, hash, false); err != nil {
			return err
		}

		require.NoError(t, f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			held, err := mailboxes.holdsGrant(otherCtx, f.connID, hash, false)
			require.NotNil(t, held)

			return err
		}), "sends do not wait for each other")
		err := f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			_, err := mailboxes.holdsGrant(otherCtx, f.connID, hash, true)
			return err
		})
		require.ErrorContains(t, err, "lock", "the change waits for the send")

		return nil
	}))
	_, err := f.raw.Exec(`UPDATE connections SET status = 'archived' WHERE id = $1`, f.connID)
	require.NoError(t, err)
	require.False(t, holds(hash), "archived")
}

// A grant notification finds its mailboxes across tenants by the grant alone, and each is locked only while it still
// holds that grant, in its own tenant and environment.
func TestGrantHoldersAreFoundAcrossTenantsAndLockedWhileHeld(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, nil))
	hash := f.svc.EncryptionService.Hash(recoveryGrant)

	holders, err := mailboxes.grantHolders(context.Background(), hash)
	require.NoError(t, err)
	require.Len(t, holders, 1)
	require.Equal(t, f.tenantID, holders[f.connID].TenantID)
	require.Equal(t, recoveryEnv, holders[f.connID].EnvironmentID)
	none, err := mailboxes.grantHolders(context.Background(), f.svc.EncryptionService.Hash("another-grant"))
	require.NoError(t, err)
	require.Empty(t, none)

	locked := func(ctx context.Context, h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			held, err := mailboxes.holdsGrant(txCtx, f.connID, h, true)
			got = held != nil

			return err
		}))

		return got
	}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.True(t, locked(ctx, hash))
	require.False(t, locked(ctx, f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")
	require.False(t, locked(types.SetEnvironmentID(ctx, "env_other"), hash), "another environment cannot lock it")
}

// Removing a mailbox archives it only while the grant it read is still the stored one, so the grant it revokes is the
// one it retired; a reconnect that swapped the grant in meanwhile leaves the mailbox in place for another try.
func TestRemovingAMailboxRetiresTheGrantItRead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		storedHash string
		archived   bool
	}{
		{"the grant read is the stored one", recoveryGrant, true},
		{"a reconnect swapped the grant in meanwhile", "newer-grant", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
			conns := f.svc.ConnectionRepo
			conn, err := conns.Get(ctx, f.connID)
			require.NoError(t, err)
			require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(tc.storedHash)}))

			err = NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID)
			_, getErr := conns.Get(ctx, f.connID)

			if tc.archived {
				require.NoError(t, err)
				require.True(t, ierr.IsNotFound(getErr), "archived")
				require.Equal(t, 1, f.revokes, "no other mailbox holds the grant")

				return
			}

			require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
			require.NoError(t, getErr, "still connected")
		})
	}
}

// A console reply's log is its request's to finish: the dispatcher never lists it, so a reply that may have gone out
// is not failed by it and offered for sending again.
func TestQueuedConsoleReplyIsNotListedForDispatch(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	reminderID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	replyID := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', 'thr_1', '{}'::jsonb, now(), now())`,
		replyID, f.tenantID, recoveryEnv)
	require.NoError(t, err)

	queued, err := f.svc.EmailLogRepo.ListQueued(ctx, 10)
	require.NoError(t, err)

	var ids []string
	for _, e := range queued {
		ids = append(ids, e.ID)
	}

	require.Contains(t, ids, reminderID)
	require.NotContains(t, ids, replyID)
}

// staleGrantMatch finds the mailbox by the grant it held before a reconnect, as a match read before it would.
type staleGrantMatch struct {
	connection.Repository
	oldHash, newHash string
}

// List returns the thread lookup's mailboxes (listed by id, outside a transaction) as they were read before the
// reconnect committed newHash: still holding oldHash.
func (r staleGrantMatch) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	conns, err := r.Repository.List(ctx, filter)
	if err != nil || filter == nil || len(filter.ConnectionIDs) == 0 || !filter.AcrossTenants {
		return conns, err
	}

	out := make([]*connection.Connection, 0, len(conns))
	for _, c := range conns {
		if c.Metadata["grant_hash"] == r.newHash {
			cp := *c
			cp.Metadata = lo.Assign(map[string]interface{}{}, c.Metadata, map[string]interface{}{"grant_hash": r.oldHash})
			c = &cp
		}

		out = append(out, c)
	}

	return out, nil
}

// staleConnections returns the connection as it was read before a reconnect committed a new grant.
type staleConnections struct {
	connection.Repository
	hash, encryptedGrant string
}

func (r staleConnections) Get(ctx context.Context, id string) (*connection.Connection, error) {
	conn, err := r.Repository.Get(ctx, id)
	if err == nil {
		conn.Metadata["grant_hash"] = r.hash
		conn.EncryptedSecretData.Nylas = &types.NylasConnectionMetadata{GrantID: r.encryptedGrant}
	}

	return conn, err
}

// A mailbox awaiting reconnection is still removed under the grant fence: the grant read with the row must still be
// the stored one, so a reconnect committed meanwhile is not archived with its new grant left live at Nylas.
func TestRemovingAMailboxAwaitingReconnectionIsStillFenced(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conns := f.svc.ConnectionRepo
	conn, err := conns.Get(ctx, f.connID)
	require.NoError(t, err)

	encryptedOld := conn.EncryptedSecretData.Nylas.GrantID
	encryptedNewer, err := f.svc.EncryptionService.Encrypt("newer-grant")
	require.NoError(t, err)

	secret := conn.EncryptedSecretData
	secret.Nylas = &types.NylasConnectionMetadata{GrantID: encryptedNewer}
	conn.EncryptedSecretData = secret
	require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{
		types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired), "grant_hash": f.svc.EncryptionService.Hash("newer-grant"),
	}))
	_, _, grantErr := NewMailboxService(f.svc.ServiceParams).grant(ctx, f.connID)
	require.Error(t, grantErr, "the mailbox cannot send")

	stale := f.mailboxes(staleConnections{Repository: conns, hash: f.svc.EncryptionService.Hash(recoveryGrant), encryptedGrant: encryptedOld})
	err = stale.Delete(ctx, f.connID)
	require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
	_, err = conns.Get(ctx, f.connID)
	require.NoError(t, err, "still connected")

	require.NoError(t, f.mailboxes(conns).Delete(ctx, f.connID), "removed once the read is current")
}

// Removing a mailbox revokes its grant, and connecting a mailbox stores its grant, under one lock per grant, so a
// reconnect is either seen as a holder before the revoke or reads the grant at Nylas after it. A removal that cannot
// take the lock keeps the mailbox, so it can be removed again.
func TestGrantRevokeAndMailboxConnectTakeTheGrantLock(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	wait := mailboxLockWait
	mailboxLockWait = 50 * time.Millisecond

	t.Cleanup(func() { mailboxLockWait = wait })

	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(recoveryGrant)}))
	holder, err := f.raw.Begin()
	require.NoError(t, err)

	defer func() { _ = holder.Rollback() }()

	_, err = holder.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "nylas_grant:"+f.svc.EncryptionService.Hash(recoveryGrant))
	require.NoError(t, err)

	err = NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID)
	require.True(t, ierr.IsServiceUnavailable(err), "the removal waits for the grant's lock: %v", err)
	require.Zero(t, f.revokes, "nothing is revoked while another holds the grant's lock")
	_, err = f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err, "the mailbox is kept to remove again")

	require.NoError(t, holder.Rollback())
	require.NoError(t, NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID), "the mailbox is removed once the lock is free")
	require.Equal(t, 1, f.revokes)
}

// A mailbox removed or reconnected while its thread is read keeps the email marked: intake skipped what was read
// with the old grant, so the next run reads the thread again with the mailbox's current connection.
func TestThreadReadAcrossAMailboxChangeIsReadAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash("newer-grant")}))

	require.True(t, ierr.IsVersionConflict(f.svc.ReconcileMailboxThread(ctx, logID)))

	var mark sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&mark))
	require.True(t, mark.Valid, "still marked, so the thread is read again")

	var threads int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threads))
	require.Zero(t, threads, "the sent message read with the old grant is not recorded either")
}

// A message matched by a grant the mailbox gave up before the message was stored is not recorded: the grant is
// re-checked under the mailbox's lock in the transaction that stores it.
func TestMessageOfAGrantTheMailboxNoLongerHoldsIsNotStored(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, _ := f.threadState(t)
	countMessages := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE email_thread_id = $1`, threadID).Scan(&n))

		return n
	}
	before := countMessages()

	// The match was read before the reconnect; the lock reads the mailbox as it is now, reconnected.
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(tenantCtx, f.connID)
	require.NoError(t, err)

	newHash := f.svc.EncryptionService.Hash("newer-grant")
	require.NoError(t, patchMailbox(tenantCtx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": newHash}))
	svc := *f.svc
	svc.ConnectionRepo = staleGrantMatch{Repository: f.svc.ConnectionRepo, oldHash: f.svc.EncryptionService.Hash(recoveryGrant), newHash: newHash}
	require.NoError(t, svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	require.Equal(t, before, countMessages(), "the message read with the old grant was skipped")
}

// patchMailbox writes patch over the stored mailbox's metadata, as a reconnect or removal would.
func patchMailbox(ctx context.Context, repo connection.Repository, conn *connection.Connection, patch map[string]interface{}) error {
	conn.Metadata = lo.Assign(map[string]interface{}{}, conn.Metadata, patch)

	return repo.Update(ctx, conn)
}
