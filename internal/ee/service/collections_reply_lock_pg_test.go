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
	if err == nil {
		err = db.Ping()
	}
	if err != nil {
		t.Skipf("skipping: no real Postgres test database (%v)", err)
	}
	if err := db.QueryRow(`SELECT 1 FROM email_messages LIMIT 1`).Err(); err != nil && err != sql.ErrNoRows {
		t.Skipf("skipping: test database has no dunning email tables (%v)", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	return db, postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil), log
}

// A reply whose recording transaction began before the reminder was approved, and so reached the case lock only
// after it, still stops the reminder: its recorded time is taken once the lock is held, not when the transaction began.
func TestCustomerReplyRecordedAfterTheApprovalStopsTheReminder(t *testing.T) {
	raw, db, log := realPostgres(t)
	p := ServiceParams{DB: db, Logger: log}
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_lockwait")
	caseID, threadID, invoiceID := types.GenerateUUIDWithPrefix("ccase"), types.GenerateUUIDWithPrefix("thr"), types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO collection_cases (id, tenant_id, environment_id, invoice_id) VALUES ($1, $2, 'env_lockwait', $3)`, caseID, tenantID, invoiceID)
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, collection_case_id, provider, provider_thread_id)
		VALUES ($1, $2, 'env_lockwait', $3, 'nylas', $1)`, threadID, tenantID, caseID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_messages", "email_threads", "collection_cases"} {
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
		if err := lockThreadCase(txCtx, p, threadID); err != nil {
			return err
		}
		if _, _, err := insertEmailMessage(txCtx, p, emailMessageRow{
			ThreadID: threadID, Direction: "inbound", ProviderMessageID: "msg-" + threadID,
			FromAddress: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, SentAt: approvedAt,
		}); err != nil {
			return err
		}
		return setCaseReplyState(txCtx, p, threadID, true, approvedAt)
	}))

	repo := entrepo.NewInvoiceReminderRepository(db, log)
	var replied bool
	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		replied, err = repo.CustomerRepliedSince(txCtx, invoiceID, approvedAt)
		return err
	}))
	require.True(t, replied, "the reply reached the case after the approval, though its transaction began before it")
}
