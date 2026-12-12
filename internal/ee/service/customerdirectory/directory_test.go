package customerdirectory

import (
	"context"
	"fmt"
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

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

func TestCompanyDomain(t *testing.T) {
	require.Equal(t, "northwindhealth.org", CompanyDomain(" AP@NorthwindHealth.org "))
	require.Empty(t, CompanyDomain("someone@gmail.com"), "a free mail provider names no company")
	require.Empty(t, CompanyDomain("not an email"))
}

// storeCustomerService serves the two customer reads the directory uses from an in-memory store.
type storeCustomerService struct {
	interfaces.CustomerService
	store *testutil.InMemoryCustomerStore
}

func (s *storeCustomerService) GetCustomer(ctx context.Context, id string) (*dto.CustomerResponse, error) {
	c, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &dto.CustomerResponse{Customer: c}, nil
}

func (s *storeCustomerService) GetCustomers(ctx context.Context, filter *types.CustomerFilter) (*dto.ListCustomersResponse, error) {
	rows, err := s.store.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	resp := &dto.ListCustomersResponse{Items: []*dto.CustomerResponse{}}
	for _, c := range rows {
		resp.Items = append(resp.Items, &dto.CustomerResponse{Customer: c})
	}
	return resp, nil
}

func seedDirectory(t *testing.T, ctx context.Context, store *testutil.InMemoryCustomerStore) {
	t.Helper()
	rows := []*customer.Customer{
		{ID: "cust_nw", Name: "Northwind Health", Email: "ap@northwindhealth.org", AddressCity: "Seattle",
			ContactPersons: []*customer.ContactPerson{{FirstName: "Dana", LastName: "Whitfield", IsPrimary: true}}},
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

func TestCustomerDirectory(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	seedDirectory(t, ctx, store)
	d := New(&storeCustomerService{store: store})

	byName, err := d.SearchByName(ctx, "northwind", 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"cust_nw", "cust_nw_eu"}, recordIDs(byName))

	limited, err := d.SearchByName(ctx, "northwind", 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)

	byEmail, err := d.SearchByEmail(ctx, "AP@northwindhealth.org", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_nw"}, recordIDs(byEmail))

	byDomain, err := d.SearchByEmail(ctx, "northwindhealth.org", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_nw"}, recordIDs(byDomain), "archived customers are hidden")

	_, err = d.SearchByEmail(ctx, "gmail.com", 10)
	require.True(t, ierr.IsValidation(err))

	got, err := d.Get(ctx, "cust_nw")
	require.NoError(t, err)
	require.Equal(t, "Northwind Health", got.Name)

	_, err = d.Get(ctx, "cust_old")
	require.Error(t, err)

	other := testutil.SetupContext()
	other = context.WithValue(other, types.CtxEnvironmentID, "env_other")
	none, err := d.SearchByName(other, "northwind", 10)
	require.NoError(t, err)
	require.Empty(t, none, "other environments see nothing")
}

func TestCustomerDirectory_ExactMatchesAreNotCrowdedOut(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	rows := []*customer.Customer{}
	for i := range directoryPageSize + 5 {
		rows = append(rows, &customer.Customer{ID: fmt.Sprintf("cust_x%02d", i), Name: "Lookalike", Email: fmt.Sprintf("xap%02d@example.com.au", i)})
	}
	rows = append(rows,
		&customer.Customer{ID: "cust_ap", Name: "Example", Email: "ap@example.com"},
		&customer.Customer{ID: "cust_billing", Name: "Example Billing", Email: "billing@example.com"})
	for i, c := range rows {
		c.TenantID, c.EnvironmentID, c.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.StatusPublished
		c.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(len(rows)-i) * time.Minute)
		require.NoError(t, store.Create(ctx, c))
	}
	d := New(&storeCustomerService{store: store})

	byEmail, err := d.SearchByEmail(ctx, "ap@example.com", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_ap"}, recordIDs(byEmail))

	byDomain, err := d.SearchByEmail(ctx, "example.com", 1)
	require.NoError(t, err)
	require.Len(t, byDomain, 1)
	require.Contains(t, []string{"cust_ap", "cust_billing"}, byDomain[0].ID)
}

func recordIDs(records []customermatch.CustomerRecord) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	return ids
}
