package service

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// realPostgres opens the migrated database named by FLEXPRICE_TEST_POSTGRES_* (the defaults match the repository's
// other real-database tests) and skips when none is reachable, so CI without a database is unaffected.
func realPostgres(t *testing.T) (*sql.DB, postgres.IClient, *logger.Logger) {
	t.Helper()
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	dsn := "host=" + env("FLEXPRICE_TEST_POSTGRES_HOST", "localhost") + " port=" + env("FLEXPRICE_TEST_POSTGRES_PORT", "55432") +
		" user=" + env("FLEXPRICE_TEST_POSTGRES_USER", "flexprice") + " password=" + env("FLEXPRICE_TEST_POSTGRES_PASSWORD", "flexprice123") +
		" dbname=" + env("FLEXPRICE_TEST_POSTGRES_DBNAME", "flexprice") + " sslmode=" + env("FLEXPRICE_TEST_POSTGRES_SSLMODE", "disable")
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Skipf("skipping: no real Postgres test database (%v)", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := db.Ping(); err != nil {
		t.Skipf("skipping: no real Postgres test database (%v)", err)
	}
	var one int
	if err := db.QueryRow(`SELECT 1 FROM email_messages LIMIT 1`).Scan(&one); err != nil && err != sql.ErrNoRows {
		t.Skipf("skipping: test database has no dunning email tables (%v)", err)
	}
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	return db, postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil), log
}

// A reply whose recording transaction began before the reminder was approved, and so reached the invoice's lock only
// after it, still stops the reminder: its recorded time is taken once the lock is held, not when the transaction began.
func TestCustomerReplyRecordedAfterTheApprovalStopsTheReminder(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)}
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_lockwait")
	threadID, invoiceID := types.GenerateUUIDWithPrefix("thr"), types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
		VALUES ($1, $2, 'env_lockwait', 'invoice', $3, 'nylas', $1, now(), now())`, threadID, tenantID, invoiceID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_messages", "email_threads"} {
			_, _ = raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, tenantID)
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
		if err := lockThreadInvoice(txCtx, p, threadID); err != nil {
			return err
		}
		if _, _, err := p.EmailThreadRepo.RecordMessage(txCtx, &emailthread.EmailMessage{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: threadID,
			Direction: emailthread.DirectionInbound, ProviderMessageID: "msg-" + threadID,
			FromAddress: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, SentAt: &approvedAt,
		}); err != nil {
			return err
		}
		return p.EmailThreadRepo.SetReplyState(txCtx, threadID, true, approvedAt)
	}))

	repo := entrepo.NewInvoiceReminderRepository(db, log)
	var replied bool
	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		replied, err = repo.AwaitingReplySince(txCtx, invoiceID, approvedAt)
		return err
	}))
	require.True(t, replied, "the reply reached the invoice after the approval, though its transaction began before it")
}

// A customer message is stored once per thread: a copy in another tenant's thread is its own row, not swallowed by
// the first, while a second delivery to the same thread is still dropped.
func TestCustomerMessageIsUniquePerThreadNotAcrossTenants(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)}
	providerMessageID := types.GenerateUUIDWithPrefix("msg")
	record := func(tenantID string) (bool, bool) {
		ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_unique")
		threadID := types.GenerateUUIDWithPrefix("thr")
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
			VALUES ($1, $2, 'env_unique', 'invoice', 'inv_1', 'nylas', 'pthread-shared', now(), now())`, threadID, tenantID)
		require.NoError(t, err)
		t.Cleanup(func() {
			for _, table := range []string{"email_messages", "email_threads"} {
				_, _ = raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, tenantID)
			}
		})
		sentAt := time.Now()
		row := func() *emailthread.EmailMessage {
			return &emailthread.EmailMessage{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: threadID,
				Direction: emailthread.DirectionInbound, ProviderMessageID: providerMessageID,
				FromAddress: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, SentAt: &sentAt}
		}
		_, first, err := p.EmailThreadRepo.RecordMessage(ctx, row())
		require.NoError(t, err)
		_, again, err := p.EmailThreadRepo.RecordMessage(ctx, row())
		require.NoError(t, err)
		return first, again
	}
	first, again := record(types.GenerateUUIDWithPrefix("tenant"))
	require.True(t, first)
	require.False(t, again, "a second delivery to the same thread is dropped")
	first, _ = record(types.GenerateUUIDWithPrefix("tenant"))
	require.True(t, first, "another tenant's thread stores its own copy")
}
