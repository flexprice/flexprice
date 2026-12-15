//go:build pgintegration

package ent_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	domainAlias "github.com/flexprice/flexprice/internal/domain/alias"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// aliasFixture pins reads to the writer and deletes the aliases the test commits for the fixture's tenants.
func aliasFixture(t *testing.T) *reminderFixture {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM aliases WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(f.ctx), types.GetTenantID(f.other)}))
		require.NoError(t, err)
	})
	return f
}

// Looking up more payer names than Postgres allows bind parameters (65,535) still works: the lookup is chunked, and a
// name in the last chunk is found.
func TestAliasFindBeyondTheBindParameterLimit(t *testing.T) {
	f := aliasFixture(t)
	repo := entrepo.NewAliasRepository(f.client, logger.NewNoopLogger())
	values := make([]string, 70000)
	for i := range values {
		values[i] = fmt.Sprintf("PAYER %d", i)
	}
	last := values[len(values)-1]
	require.NoError(t, repo.Create(f.ctx, &domainAlias.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS),
		EntityID: "cust_last_" + f.run, EntityType: types.AliasEntityTypeCustomer, ValueNormalized: last,
		SourceType: types.AliasSourceBankTransaction, SourceID: "btxn_last", BaseModel: types.GetDefaultBaseModel(f.ctx)}))
	found, err := repo.Find(f.ctx, types.AliasEntityTypeCustomer, values)
	require.NoError(t, err)
	require.Equal(t, map[string]string{last: "cust_last_" + f.run}, found)
}

// The latest confirmation owns an alias: another customer's is turned off, the same customer's moves to the new line.
func TestAliasCreateReplacesAndMoves(t *testing.T) {
	f := aliasFixture(t)
	repo := entrepo.NewAliasRepository(f.client, logger.NewNoopLogger())
	alias := func(customerID, lineID string) *domainAlias.Alias {
		return &domainAlias.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS), EntityID: customerID,
			EntityType: types.AliasEntityTypeCustomer, ValueNormalized: "PAYER-" + f.run, SourceType: types.AliasSourceBankTransaction,
			SourceID: lineID, BaseModel: types.GetDefaultBaseModel(f.ctx)}
	}
	require.NoError(t, repo.Create(f.ctx, alias("cust_a_"+f.run, "btxn_1")))
	require.NoError(t, repo.Create(f.ctx, alias("cust_b_"+f.run, "btxn_2")))
	require.NoError(t, repo.Create(f.ctx, alias("cust_b_"+f.run, "btxn_3")))

	found, err := repo.Find(f.ctx, types.AliasEntityTypeCustomer, []string{"PAYER-" + f.run})
	require.NoError(t, err)
	require.Equal(t, "cust_b_"+f.run, found["PAYER-"+f.run])
	source := func(customerID string) string {
		items, _, err := repo.List(f.ctx, &types.AliasFilter{QueryFilter: types.NewDefaultQueryFilter(), EntityID: customerID})
		require.NoError(t, err)
		require.Len(t, items, 1)
		return items[0].SourceID
	}
	require.Equal(t, "btxn_3", source("cust_b_"+f.run), "the alias moved to the latest line")
	all, total, err := repo.List(f.ctx, nil)
	require.NoError(t, err, "no filter reads the default page")
	require.Equal(t, 1, total, "the other customer's alias is turned off")
	require.Equal(t, "cust_b_"+f.run, all[0].EntityID)
}

// Inside a caller's transaction, losing the race for a payer to a concurrent confirmation fails Create, because the
// violation aborted that transaction.
func TestAliasCreateConflictInCallerTransaction(t *testing.T) {
	f := aliasFixture(t)
	repo := entrepo.NewAliasRepository(f.client, logger.NewNoopLogger())
	value := "RACE-" + f.run
	other, err := f.client.Writer(f.ctx).Tx(f.ctx)
	require.NoError(t, err)
	defer func() { _ = other.Rollback() }()
	_, err = other.ExecContext(f.ctx, `INSERT INTO aliases (id, tenant_id, environment_id, status, created_at, updated_at,
		entity_id, entity_type, value_normalized, source_type, source_id)
		VALUES ($1,$2,$3,'published',now(),now(),$4,'customer',$5,'bank_transaction','btxn_first')`,
		"alias_first_"+f.run, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx), "cust_first_"+f.run, value)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- f.client.WithTx(f.ctx, func(txCtx context.Context) error {
			return repo.Create(txCtx, &domainAlias.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS),
				EntityID: "cust_second_" + f.run, EntityType: types.AliasEntityTypeCustomer, ValueNormalized: value,
				SourceType: types.AliasSourceBankTransaction, SourceID: "btxn_second", BaseModel: types.GetDefaultBaseModel(f.ctx)})
		})
	}()
	// Commit the first alias only once the second insert waits on it.
	require.Eventually(t, func() bool {
		var waiting int
		rows, err := f.client.Writer(context.Background()).QueryContext(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'INSERT INTO "aliases"%'`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		require.True(t, rows.Next())
		require.NoError(t, rows.Scan(&waiting))
		return waiting > 0
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, other.Commit())

	err = <-done
	require.True(t, ierr.IsAlreadyExists(err), "err: %v", err)
}

// Reusing an alias id for another value is an id conflict, reported as already exists; the alias's customer stays
// readable after the alias is replaced.
func TestAliasCreateDuplicateIDAndLinkedCustomer(t *testing.T) {
	f := aliasFixture(t)
	repo := entrepo.NewAliasRepository(f.client, logger.NewNoopLogger())
	alias := func(id, customerID, value string) *domainAlias.Alias {
		return &domainAlias.Alias{ID: id, EntityID: customerID, EntityType: types.AliasEntityTypeCustomer, ValueNormalized: value,
			SourceType: types.AliasSourceBankTransaction, SourceID: "btxn_1", BaseModel: types.GetDefaultBaseModel(f.ctx)}
	}
	first := "alias_dup_" + f.run
	require.NoError(t, repo.Create(f.ctx, alias(first, "cust_a_"+f.run, "V1-"+f.run)))
	err := repo.Create(f.ctx, alias(first, "cust_a_"+f.run, "V2-"+f.run))
	require.True(t, ierr.IsAlreadyExists(err), "err: %v", err)

	require.NoError(t, repo.Create(f.ctx, alias("alias_b_"+f.run, "cust_b_"+f.run, "V1-"+f.run)))
	customerID, err := repo.GetLinkedCustomerID(f.ctx, first)
	require.NoError(t, err)
	require.Equal(t, "cust_a_"+f.run, customerID, "a replaced alias still names its customer")
}
