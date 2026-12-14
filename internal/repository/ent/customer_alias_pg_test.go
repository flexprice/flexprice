//go:build pgintegration

package ent_test

import (
	"fmt"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Looking up more payer names than Postgres allows bind parameters (65,535) still works: the lookup is chunked.
func TestCustomerAliasFindBeyondTheBindParameterLimit(t *testing.T) {
	f := newReminderFixture(t)
	repo := entrepo.NewCustomerAliasRepository(f.client, logger.NewNoopLogger())
	values := make([]string, 70000)
	for i := range values {
		values[i] = fmt.Sprintf("PAYER %d", i)
	}
	found, err := repo.Find(f.ctx, types.CustomerAliasKindName, values)
	require.NoError(t, err)
	require.Empty(t, found)
}

// The latest confirmation owns an alias: another customer's is turned off, the same customer's moves to the new line.
func TestCustomerAliasCreateReplacesAndMoves(t *testing.T) {
	f := newReminderFixture(t)
	repo := entrepo.NewCustomerAliasRepository(f.client, logger.NewNoopLogger())
	alias := func(customerID, lineID string) *domainCustomer.Alias {
		return &domainCustomer.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER_ALIAS), CustomerID: customerID,
			Kind: types.CustomerAliasKindAccount, ValueNormalized: "ACCT-" + f.run, SourceType: lo.ToPtr(types.CustomerAliasSourceBankTransaction),
			SourceID: lo.ToPtr(lineID), BaseModel: types.GetDefaultBaseModel(f.ctx)}
	}
	require.NoError(t, repo.Create(f.ctx, alias("cust_a_"+f.run, "btxn_1")))
	require.NoError(t, repo.Create(f.ctx, alias("cust_b_"+f.run, "btxn_2")))
	require.NoError(t, repo.Create(f.ctx, alias("cust_b_"+f.run, "btxn_3")))

	found, err := repo.Find(f.ctx, types.CustomerAliasKindAccount, []string{"ACCT-" + f.run})
	require.NoError(t, err)
	require.Equal(t, "cust_b_"+f.run, found["ACCT-"+f.run])
	require.NoError(t, repo.DeactivateLearned(f.ctx, "btxn_2", "cust_b_"+f.run))
	found, err = repo.Find(f.ctx, types.CustomerAliasKindAccount, []string{"ACCT-" + f.run})
	require.NoError(t, err)
	require.Equal(t, "cust_b_"+f.run, found["ACCT-"+f.run], "the alias now belongs to btxn_3")
	require.NoError(t, repo.DeactivateLearned(f.ctx, "btxn_3", "cust_b_"+f.run))
	found, err = repo.Find(f.ctx, types.CustomerAliasKindAccount, []string{"ACCT-" + f.run})
	require.NoError(t, err)
	require.Empty(t, found)

	// Relearned with no source, the alias drops the old one: undoing that old line no longer forgets it.
	require.NoError(t, repo.Create(f.ctx, alias("cust_c_"+f.run, "btxn_4")))
	unsourced := alias("cust_c_"+f.run, "")
	unsourced.SourceType, unsourced.SourceID = nil, nil
	require.NoError(t, repo.Create(f.ctx, unsourced))
	require.NoError(t, repo.DeactivateLearned(f.ctx, "btxn_4", "cust_c_"+f.run))
	found, err = repo.Find(f.ctx, types.CustomerAliasKindAccount, []string{"ACCT-" + f.run})
	require.NoError(t, err)
	require.Equal(t, "cust_c_"+f.run, found["ACCT-"+f.run])
}
