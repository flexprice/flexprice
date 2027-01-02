package customer

import (
	"context"
	"fmt"
	"testing"
	"time"

	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func seedCustomers(ctx context.Context, t *testing.T, store *testutil.InMemoryCustomerStore) {
	t.Helper()
	rows := []*domainCustomer.Customer{
		{ID: "cust_nw", Name: "Northwind Health", Email: "ap@northwindhealth.org", AddressCity: "Seattle",
			ContactPersons: []*domainCustomer.ContactPerson{{FirstName: "Dana", LastName: "Whitfield", IsPrimary: true}}},
		{ID: "cust_nw_eu", Name: "Northwind Health Europe", Email: "eu@northwind.eu"},
		{ID: "cust_old", Name: "Northwind Old", Email: "old@northwindhealth.org", BaseModel: types.BaseModel{Status: types.StatusArchived}},
		{ID: "cust_gmail", Name: "Solo Founder", Email: "solo@gmail.com"},
	}
	for _, c := range rows {
		c.TenantID = types.GetTenantID(ctx)
		c.EnvironmentID = types.GetEnvironmentID(ctx)
		if c.Status == "" {
			c.Status = types.StatusPublished
		}
		require.NoError(t, store.Create(ctx, c))
	}
}

func TestCustomerLookups(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	seedCustomers(ctx, t, store)
	d := &CustomerSuggestionService{customers: testutil.NewStoreCustomerService(store)}

	byName, err := d.searchByName(ctx, "northwind", 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"cust_nw", "cust_nw_eu"}, recordIDs(byName))

	limited, err := d.searchByName(ctx, "northwind", 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)

	byEmail, err := d.searchByEmail(ctx, "AP@northwindhealth.org", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_nw"}, recordIDs(byEmail))

	byDomain, err := d.searchByEmail(ctx, "northwindhealth.org", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_nw"}, recordIDs(byDomain), "archived customers are hidden")

	_, err = d.searchByEmail(ctx, "gmail.com", 10)
	require.True(t, ierr.IsValidation(err))

	got, err := d.getCustomer(ctx, "cust_nw")
	require.NoError(t, err)
	require.Equal(t, "Northwind Health", got.Name)

	_, err = d.getCustomer(ctx, "cust_old")
	require.Error(t, err)

	resolved, err := d.resolve(ctx, []string{"NORTHWIND HEALTH INC", "NORTHWIND", "NORTHWIND OLD", "SOLO FOUNDER"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"NORTHWIND HEALTH INC": "cust_nw", "SOLO FOUNDER": "cust_gmail"},
		lo.MapValues(resolved, func(r *CustomerRecord, _ string) string { return r.ID }),
		"only names exactly one published customer has")

	other := testutil.SetupContext()
	other = context.WithValue(other, types.CtxEnvironmentID, "env_other")
	none, err := d.searchByName(other, "northwind", 10)
	require.NoError(t, err)
	require.Empty(t, none, "other environments see nothing")
}

// resolve counts every customer whose name normalizes the same, whatever its punctuation, and resolves nothing from a
// full page; both come back as nil, apart from a name no customer has.
func TestResolve_SeesEveryEquivalentName(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	rows := []*domainCustomer.Customer{
		{ID: "cust_quill", Name: "Quill Ink"},
		{ID: "cust_quill_amp", Name: "Quill & Ink"},
		{ID: "cust_acme", Name: "Acme"},
	}
	for i := range resolveLimit {
		rows = append(rows, &domainCustomer.Customer{ID: fmt.Sprintf("cust_div%03d", i), Name: fmt.Sprintf("Acme Division %03d", i)})
	}
	for i, c := range rows {
		c.TenantID, c.EnvironmentID, c.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.StatusPublished
		c.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(len(rows)-i) * time.Minute)
		require.NoError(t, store.Create(ctx, c))
	}
	d := &CustomerSuggestionService{customers: testutil.NewStoreCustomerService(store)}

	resolved, err := d.resolve(ctx, []string{"QUILL INK", "ACME"})
	require.NoError(t, err)
	require.Equal(t, map[string]*CustomerRecord{"QUILL INK": nil, "ACME": nil}, resolved,
		"two customers normalize to quill ink; acme's page is full: both are unsure, not missing")
}

func recordIDs(records []*CustomerRecord) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestNormalizeName(t *testing.T) {
	tests := map[string]string{
		"Northwind Health, Inc.": "northwind health",
		"northwind health":       "northwind health",
		"ACME Corp. Ltd":         "acme",
		"Globex Private Limited": "globex",
		"The Co":                 "the",
		"  Initech, L.L.C.  ":    "initech",
		"":                       "",
		"Acme 東京":                "acme 東京",
		"Müller & Söhne GmbH":    "müller söhne",
	}
	for in, want := range tests {
		require.Equal(t, want, NormalizeName(in), in)
	}
	require.NotEqual(t, NormalizeName("Acme 東京"), NormalizeName("Acme 大阪"))
}
