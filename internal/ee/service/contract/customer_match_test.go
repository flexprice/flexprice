package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

type fakeMatcher struct {
	result     *suggestion.CustomerSuggestion
	err        error
	configured bool
	requests   []*customersuggestion.CustomerRequest
}

func (f *fakeMatcher) Type() types.SuggestionType { return types.SuggestionTypeCustomer }

func (f *fakeMatcher) Suggest(_ context.Context, req *customersuggestion.CustomerRequest) ([]*suggestion.Suggestion, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	if f.result.Evidence == nil {
		f.result.Evidence = &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI}
	}
	return []*suggestion.Suggestion{{Ref: req.Items[0].Ref, Type: types.SuggestionTypeCustomer, Customer: f.result}}, nil
}

func (f *fakeMatcher) IsConfigured() bool { return f.configured }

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

func seedCustomers(t *testing.T, ctx context.Context, store *testutil.InMemoryCustomerStore) {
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

func extractedContract(t *testing.T, ctx context.Context, f *ingestFixture) string {
	t.Helper()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)
	require.NoError(t, f.svc.Process(ctx, c.ID()))
	return c.ID()
}

func storedMatch(t *testing.T, ctx context.Context, f *ingestFixture, id string) (*extraction.CustomerMatch, *extraction.ToCheck) {
	t.Helper()
	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	var out extraction.Extraction
	require.NoError(t, json.Unmarshal(stored.Extraction(), &out))
	return out.Result.CustomerMatch, out.Result.ToCheck
}

func candidate(id string, confidence int, signals ...string) *suggestion.CustomerCandidate {
	return &suggestion.CustomerCandidate{CustomerID: id, Evidence: &suggestion.SuggestionEvidence{
		Source: types.SuggestionSourceAI, Confidence: confidence, Signals: signals, Reason: "reason " + id}}
}

func TestMatchCustomer_Statuses(t *testing.T) {
	tests := []struct {
		name       string
		result     *suggestion.CustomerSuggestion
		wantStatus string
		wantID     string
		wantConf   int
		wantCands  []string
		wantCheck  int
	}{
		{
			name: "confident match becomes existing",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 93, customersuggestion.SignalExactName, customersuggestion.SignalEmailDomain),
				candidate("cust_nw_eu", 50, customersuggestion.SignalNameVariant),
			}},
			wantStatus: CustomerMatchExisting, wantID: "cust_nw", wantConf: 93, wantCands: []string{"cust_nw", "cust_nw_eu"},
		},
		{
			name: "close runner-up needs a person",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 90, customersuggestion.SignalNameVariant),
				candidate("cust_nw_eu", 85, customersuggestion.SignalNameVariant),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 90, wantCands: []string{"cust_nw", "cust_nw_eu"}, wantCheck: 1,
		},
		{
			name: "evidence that does not hold lowers the score",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw_eu", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw_eu", 95, customersuggestion.SignalExactName, customersuggestion.SignalEmailExact),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 65, wantCands: []string{"cust_nw_eu"}, wantCheck: 1,
		},
		{
			name: "a sole candidate whose every claim fails is not linked",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw_eu", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw_eu", 100, customersuggestion.SignalEmailExact),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 85, wantCands: []string{"cust_nw_eu"}, wantCheck: 1,
		},
		{
			name: "an address claim without a stored city is dropped",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw_eu", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw_eu", 99, customersuggestion.SignalNameVariant, customersuggestion.SignalAddress),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 84, wantCands: []string{"cust_nw_eu"}, wantCheck: 1,
		},
		{
			name: "a name variant alone is not linked",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 95, customersuggestion.SignalNameVariant),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 95, wantCands: []string{"cust_nw"}, wantCheck: 1,
		},
		{
			name: "a claim the code cannot check is dropped",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 95, customersuggestion.SignalExactName, "tax_id"),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 80, wantCands: []string{"cust_nw"}, wantCheck: 1,
		},
		{
			name: "a contact person that matches the stored contact holds",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 95, customersuggestion.SignalExactName, customersuggestion.SignalContactPerson),
			}},
			wantStatus: CustomerMatchExisting, wantID: "cust_nw", wantConf: 95, wantCands: []string{"cust_nw"},
		},
		{
			name: "a contact person claim without a stored contact is dropped",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_nw_eu", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw_eu", 95, customersuggestion.SignalNameVariant, customersuggestion.SignalContactPerson),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 80, wantCands: []string{"cust_nw_eu"}, wantCheck: 1,
		},
		{
			name: "no best answer stays possible",
			result: &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_nw", 92, customersuggestion.SignalExactName),
			}},
			wantStatus: CustomerMatchPossible, wantConf: 92, wantCands: []string{"cust_nw"}, wantCheck: 1,
		},
		{
			name: "archived, unknown and weak candidates are dropped",
			result: &suggestion.CustomerSuggestion{CustomerID: "cust_old", Candidates: []*suggestion.CustomerCandidate{
				candidate("cust_old", 99), candidate("cust_missing", 99), candidate("cust_nw_eu", 30),
			}},
			wantStatus: CustomerMatchNew, wantCands: []string{},
		},
		{
			name:       "nothing found",
			result:     &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}},
			wantStatus: CustomerMatchNew, wantCands: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			seedCustomers(t, ctx, f.customers)
			f.matcher.result = tt.result
			id := extractedContract(t, ctx, f)

			require.NoError(t, f.svc.MatchCustomer(ctx, id))

			match, toCheck := storedMatch(t, ctx, f, id)
			require.Equal(t, tt.wantStatus, match.Status)
			require.Equal(t, tt.wantID, match.CustomerID)
			require.Equal(t, tt.wantConf, match.Confidence)
			ids := []string{}
			for _, c := range match.Candidates {
				ids = append(ids, c.CustomerID)
			}
			require.Equal(t, tt.wantCands, ids)
			require.Equal(t, tt.wantCheck, toCheck.Customer)
			require.Equal(t, 9+tt.wantCheck, toCheck.Total, "notice, renewal and billing structure are not counted")
		})
	}
}

func TestMatchCustomer_ExistingCarriesCustomerDetails(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	f.matcher.result = &suggestion.CustomerSuggestion{Evidence: &suggestion.SuggestionEvidence{Model: "m", Steps: 3}, CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
		candidate("cust_nw", 96, customersuggestion.SignalExactName, customersuggestion.SignalEmailDomain, customersuggestion.SignalAddress),
	}}
	id := extractedContract(t, ctx, f)

	require.NoError(t, f.svc.MatchCustomer(ctx, id))

	match, _ := storedMatch(t, ctx, f, id)
	require.Equal(t, &extraction.CustomerMatch{
		Status: CustomerMatchExisting, CustomerID: "cust_nw", Name: "Northwind Health", Confidence: 96,
		MatchedOn: []string{customersuggestion.SignalExactName, customersuggestion.SignalEmailDomain, customersuggestion.SignalAddress},
		Reason:    "reason cust_nw", Model: "m", Steps: 3,
		Candidates: []extraction.MatchCandidate{{
			CustomerID: "cust_nw", Name: "Northwind Health", Email: "ap@northwindhealth.org", Confidence: 96,
			MatchedOn: []string{customersuggestion.SignalExactName, customersuggestion.SignalEmailDomain, customersuggestion.SignalAddress},
			Reason:    "reason cust_nw",
		}},
	}, match)
	require.Equal(t, &customersuggestion.CustomerRequest{
		Subject: types.SuggestionSubjectContract,
		Items: []*customersuggestion.CustomerQuery{{
			Ref: "customer", Name: "Northwind Health, Inc.", Email: "ap@northwindhealth.org",
			Address: "1200 Harbor Boulevard, Seattle, WA 98101", Contact: "Dana Whitfield, Chief Financial Officer",
		}},
	}, f.matcher.requests[0])
}

func TestMatchCustomer_RetrySafe(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	f.matcher.result = &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}
	id := extractedContract(t, ctx, f)

	require.NoError(t, f.svc.MatchCustomer(ctx, id))
	require.NoError(t, f.svc.MatchCustomer(ctx, id))
	require.NoError(t, f.svc.MarkCustomerMatchUnavailable(ctx, id, "late failure"))

	require.Len(t, f.matcher.requests, 1)
	match, _ := storedMatch(t, ctx, f, id)
	require.Equal(t, CustomerMatchNew, match.Status)
}

func TestMatchCustomer_ProviderErrorIsReturnedForRetry(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.matcher.err = ierr.NewError("rate limited").Mark(ierr.ErrTooManyRequests)
	id := extractedContract(t, ctx, f)

	require.Error(t, f.svc.MatchCustomer(ctx, id))
	match, _ := storedMatch(t, ctx, f, id)
	require.Equal(t, CustomerMatchPending, match.Status)

	require.NoError(t, f.svc.MarkCustomerMatchUnavailable(ctx, id, "The AI provider is rate limiting requests"))
	match, _ = storedMatch(t, ctx, f, id)
	require.Equal(t, &extraction.CustomerMatch{Status: CustomerMatchUnavailable, Reason: "The AI provider is rate limiting requests"}, match)
}

// failingCustomerService fails every customer read, as a database outage would.
type failingCustomerService struct {
	interfaces.CustomerService
}

func (s *failingCustomerService) GetCustomer(context.Context, string) (*dto.CustomerResponse, error) {
	return nil, ierr.NewError("connection refused").Mark(ierr.ErrDatabase)
}

func TestMatchCustomer_LookupFailureIsReturnedForRetry(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.matcher.result = &suggestion.CustomerSuggestion{CustomerID: "cust_nw", Candidates: []*suggestion.CustomerCandidate{
		candidate("cust_nw", 95, customersuggestion.SignalExactName),
	}}
	id := extractedContract(t, ctx, f)
	f.svc.directory = newCustomerDirectory(&failingCustomerService{})

	require.Error(t, f.svc.MatchCustomer(ctx, id))
	match, _ := storedMatch(t, ctx, f, id)
	require.Equal(t, CustomerMatchPending, match.Status)
}

func TestMatchCustomer_NoCustomerDetails(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.extractor.out.Result.Customer = extraction.Customer{}
	id := extractedContract(t, ctx, f)

	require.NoError(t, f.svc.MatchCustomer(ctx, id))
	require.Empty(t, f.matcher.requests)
	match, _ := storedMatch(t, ctx, f, id)
	require.Equal(t, CustomerMatchNew, match.Status)
}

func TestMatchCustomer_DisabledMarksUnavailableAtExtraction(t *testing.T) {
	tests := []struct {
		name       string
		configure  func(*ingestFixture)
		wantReason string
	}{
		{name: "turned off", configure: func(f *ingestFixture) { f.svc.config.CustomerMatch.Enabled = false }, wantReason: "Customer matching is turned off"},
		{name: "not configured", configure: func(f *ingestFixture) { f.matcher.configured = false }, wantReason: "Customer matching is unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			tt.configure(f)
			id := extractedContract(t, ctx, f)

			match, _ := storedMatch(t, ctx, f, id)
			require.Equal(t, CustomerMatchUnavailable, match.Status)
			require.Equal(t, tt.wantReason, match.Reason)
			require.NoError(t, f.svc.MatchCustomer(ctx, id))
			require.Empty(t, f.matcher.requests)
		})
	}
}

func TestMatchCustomer_SkipsUntilExtractionCompletes(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)

	require.NoError(t, f.svc.MatchCustomer(ctx, c.ID()))
	require.Empty(t, f.matcher.requests)
}

func TestCustomerDirectory(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	seedCustomers(t, ctx, store)
	d := newCustomerDirectory(&storeCustomerService{store: store})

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

	resolved, err := d.Resolve(ctx, []string{"NORTHWIND HEALTH INC", "NORTHWIND", "NORTHWIND OLD", "SOLO FOUNDER"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"NORTHWIND HEALTH INC": "cust_nw", "SOLO FOUNDER": "cust_gmail"},
		lo.MapValues(resolved, func(r *customersuggestion.CustomerRecord, _ string) string { return r.ID }),
		"only names exactly one published customer has")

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
	d := newCustomerDirectory(&storeCustomerService{store: store})

	byEmail, err := d.SearchByEmail(ctx, "ap@example.com", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"cust_ap"}, recordIDs(byEmail))

	byDomain, err := d.SearchByEmail(ctx, "example.com", 1)
	require.NoError(t, err)
	require.Len(t, byDomain, 1)
	require.Contains(t, []string{"cust_ap", "cust_billing"}, byDomain[0].ID)

	resolved, err := d.Resolve(ctx, []string{"EXAMPLE", "LOOKALIKE"})
	require.NoError(t, err)
	require.Equal(t, []string{"EXAMPLE"}, lo.Keys(resolved), "a name many customers share is not resolved")
	require.Equal(t, "cust_ap", resolved["EXAMPLE"].ID)
}

// Resolve counts every customer whose name normalizes the same, whatever its punctuation, and resolves nothing from a
// scan cut short at its page limit.
func TestCustomerDirectory_ResolveSeesEveryEquivalentName(t *testing.T) {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	rows := []*customer.Customer{
		{ID: "cust_quill", Name: "Quill Ink"},
		{ID: "cust_quill_amp", Name: "Quill & Ink"},
		{ID: "cust_acme", Name: "Acme"},
	}
	for i := range directoryPageSize * directoryMaxPages {
		rows = append(rows, &customer.Customer{ID: fmt.Sprintf("cust_div%03d", i), Name: fmt.Sprintf("Acme Division %03d", i)})
	}
	for i, c := range rows {
		c.TenantID, c.EnvironmentID, c.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.StatusPublished
		c.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(len(rows)-i) * time.Minute)
		require.NoError(t, store.Create(ctx, c))
	}
	d := newCustomerDirectory(&storeCustomerService{store: store})

	resolved, err := d.Resolve(ctx, []string{"QUILL INK", "ACME"})
	require.NoError(t, err)
	require.Empty(t, resolved, "two customers normalize to quill ink; acme's scan stops before its last page")
}

func recordIDs(records []*customersuggestion.CustomerRecord) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	return ids
}
