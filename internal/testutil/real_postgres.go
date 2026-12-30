package testutil

import (
	"database/sql"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	_ "github.com/lib/pq" // the Postgres driver sql.Open names
	"github.com/stretchr/testify/require"
)

// RealPostgres opens the migrated database named by FLEXPRICE_TEST_POSTGRES_* (the defaults match the repository's
// other real-database tests). It skips only when none of those is set, so CI without a database is unaffected; a run
// that names a database fails when it is unreachable or unmigrated. Test-only variables, so a shell holding the
// service's own FLEXPRICE_POSTGRES_* settings never points these writes at that database.
func RealPostgres(t *testing.T) (*sql.DB, postgres.IClient, *logger.Logger) {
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
