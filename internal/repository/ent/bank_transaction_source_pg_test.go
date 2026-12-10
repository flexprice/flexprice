//go:build pgintegration

package ent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// A bank line written before the source column existed reads back as statement_upload.
//
// Run with: go test -tags pgintegration ./internal/repository/ent -run TestBankTransactionSourceDefault
func TestBankTransactionSourceDefault(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { _ = client.Close() })

	run := strings.ReplaceAll(types.GenerateUUID(), "-", "")[:12]
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_pg_"+run), "env_pg_"+run)
	writer := client.Writer(ctx)
	t.Cleanup(func() {
		_, err := writer.ExecContext(context.Background(), "DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(ctx))
		require.NoError(t, err)
	})

	id := "btxn_pg_" + run
	now := time.Now().UTC()
	_, err = writer.ExecContext(ctx, `INSERT INTO bank_transactions
		(id, tenant_id, environment_id, status, created_at, updated_at, fingerprint, amount, currency, value_date)
		VALUES ($1, $2, $3, 'published', $4, $4, $5, 100, 'usd', $4)`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), now, "fp_"+run)
	require.NoError(t, err)

	line, err := entrepo.NewBankTransactionRepository(client, log).Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, types.BankTransactionSourceStatementUpload, line.Source)
}
