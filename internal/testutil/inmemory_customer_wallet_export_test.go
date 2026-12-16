package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func exportStoreCtx() context.Context {
	return types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
}

func seedExportCustomers(t *testing.T, ctx context.Context) *InMemoryCustomerStore {
	t.Helper()
	store := NewInMemoryCustomerStore()
	add := func(id, tenant, email string, status types.Status, meta map[string]string) {
		require.NoError(t, store.Create(ctx, &customer.Customer{
			ID: id, ExternalID: "ext-" + id, Email: email, Metadata: meta,
			EnvironmentID: "e1",
			BaseModel:     types.BaseModel{TenantID: tenant, Status: status},
		}))
	}
	add("c1", "t1", "a@x.io", types.StatusPublished, map[string]string{"tier": "gold"})
	add("c2", "t1", "b@x.io", types.StatusArchived, nil)
	add("c3", "t1", "c@x.io", types.StatusDeleted, nil)
	add("c4", "t1", "d@x.io", types.StatusPublished, map[string]string{"tier": "silver"})
	add("c5", "t2", "e@x.io", types.StatusPublished, nil)
	return store
}

func archivedFilter() *types.CustomerFilter {
	f := types.NewNoLimitCustomerFilter()
	f.QueryFilter.Status = lo.ToPtr(types.StatusArchived)
	return f
}

func TestInMemoryCustomerStore_ExportListings(t *testing.T) {
	ctx := exportStoreCtx()
	store := seedExportCustomers(t, ctx)

	ids := func(items []*customer.Customer) []string {
		return lo.Map(items, func(c *customer.Customer, _ int) string { return c.ID })
	}

	tests := []struct {
		name    string
		filter  *types.CustomerFilter
		afterID string
		limit   int
		want    []string
	}{
		{"nil filter is published only", nil, "", 0, []string{"c1", "c4"}},
		{"explicit filters list keeps archived", &types.CustomerFilter{Filters: []*types.FilterCondition{}}, "", 0, []string{"c1", "c2", "c4"}},
		{"archived status filter", archivedFilter(), "", 0, []string{"c2"}},
		{"email filter", &types.CustomerFilter{Email: "D@x.io"}, "", 0, []string{"c4"}},
		{"metadata filter", &types.CustomerFilter{MetadataFilter: &types.MetadataFilter{Metadata: map[string]string{"tier": "gold"}}}, "", 0, []string{"c1"}},
		{"after id", nil, "c1", 0, []string{"c4"}},
		{"limit", nil, "", 1, []string{"c1"}},
		{"after id and limit", &types.CustomerFilter{Filters: []*types.FilterCondition{}}, "c1", 1, []string{"c2"}},
		{"past the end", nil, "c4", 5, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := store.ListByFilterPage(ctx, tt.filter, tt.afterID, tt.limit)
			require.NoError(t, err)
			require.Equal(t, tt.want, ids(page))

			metaPage, err := store.ListMetadataPageByFilter(ctx, tt.filter, tt.afterID, tt.limit)
			require.NoError(t, err)
			require.Equal(t, tt.want, ids(metaPage))
		})
	}
}

func TestInMemoryCustomerStore_ListRefsByFilter(t *testing.T) {
	ctx := exportStoreCtx()
	store := seedExportCustomers(t, ctx)

	refs, err := store.ListRefsByFilter(ctx, nil, 0)
	require.NoError(t, err)
	require.ElementsMatch(t, []customer.Ref{{ID: "c1", ExternalID: "ext-c1", Status: types.StatusPublished}, {ID: "c4", ExternalID: "ext-c4", Status: types.StatusPublished}}, refs)

	refs, err = store.ListRefsByFilter(ctx, archivedFilter(), 5)
	require.NoError(t, err)
	require.Equal(t, []customer.Ref{{ID: "c2", ExternalID: "ext-c2", Status: types.StatusArchived}}, refs)

	refs, err = store.ListRefsByFilter(ctx, nil, 2)
	require.NoError(t, err)
	require.Len(t, refs, 2)

	_, err = store.ListRefsByFilter(ctx, nil, 1)
	require.Error(t, err)
	require.True(t, ierr.IsValidation(err))
	require.Contains(t, err.Error(), "more than 1 customers")
}

func seedExportWallets(t *testing.T, ctx context.Context) *InMemoryWalletStore {
	t.Helper()
	store := NewInMemoryWalletStore()
	at := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	addWallet := func(id, tenant, customerID string) {
		require.NoError(t, store.CreateWallet(ctx, &wallet.Wallet{
			ID: id, CustomerID: customerID, Name: id, CreditBalance: decimal.NewFromInt(10),
			EnvironmentID: "e1", BaseModel: types.BaseModel{TenantID: tenant},
		}))
	}
	addTopup := func(id, walletID string) {
		require.NoError(t, store.CreateTransaction(ctx, &wallet.Transaction{
			ID: id, WalletID: walletID, Type: types.TransactionTypeCredit, Amount: decimal.NewFromInt(5),
			EnvironmentID: "e1", BaseModel: types.BaseModel{TenantID: "t1", CreatedAt: at},
		}))
	}
	addWallet("w1", "t1", "c1")
	addWallet("w2", "t1", "c2")
	addWallet("w3", "t1", "c1")
	addWallet("w4", "t2", "c1")
	addTopup("tx1", "w1")
	addTopup("tx2", "w2")
	addTopup("tx3", "w3")
	return store
}

func TestInMemoryWalletStore_ListWalletIDsByCustomerIDs(t *testing.T) {
	ctx := exportStoreCtx()
	store := seedExportWallets(t, ctx)

	tests := []struct {
		name        string
		tenant      string
		customerIDs []string
		want        []string
	}{
		{"one customer sorted, tenant scoped", "t1", []string{"c1"}, []string{"w1", "w3"}},
		{"two customers", "t1", []string{"c1", "c2"}, []string{"w1", "w2", "w3"}},
		{"other tenant", "t2", []string{"c1"}, []string{"w4"}},
		{"unknown customer", "t1", []string{"zz"}, nil},
		{"empty list", "t1", []string{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.ListWalletIDsByCustomerIDs(ctx, tt.tenant, "e1", tt.customerIDs)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestInMemoryWalletStore_GetCreditTopupsForExport_CustomerIDs(t *testing.T) {
	ctx := exportStoreCtx()
	store := seedExportWallets(t, ctx)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		customerIDs []string
		want        []string
	}{
		{"nil means every customer", nil, []string{"tx1", "tx2", "tx3"}},
		{"one customer", []string{"c1"}, []string{"tx1", "tx3"}},
		{"other customer", []string{"c2"}, []string{"tx2"}},
		{"empty list matches none", []string{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := store.GetCreditTopupsForExport(ctx, "t1", "e1", start, end, 100, 0, tt.customerIDs)
			require.NoError(t, err)
			got := lo.Map(rows, func(r *wallet.CreditTopupsExportData, _ int) string { return r.TopupID })
			require.ElementsMatch(t, tt.want, got)
		})
	}
}
