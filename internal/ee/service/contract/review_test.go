package contract

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestGetReview_StartsFromTheExtraction(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 0, got.Version)
	require.Empty(t, got.Edited)
	require.Empty(t, got.Confirmed)
	require.Nil(t, got.Customer)
	require.Equal(t, northwind().Charges[0].Amount.Value, got.Result.Charges[0].Amount.Value)
	require.Equal(t, "2027-10-31", got.Result.Derived.EndDate.Value)

	_, wantToCheck := storedMatch(t, ctx, f, id)
	wantToCheck.Charges += 3
	wantToCheck.Promises++
	wantToCheck.Total += 4
	require.Equal(t, wantToCheck, got.Result.ToCheck, "with no products every charge needs a product decision, and a charge with no amount leaves the promises to check")
	require.Empty(t, got.Products)
}

func TestSaveReviewStep_EditsAndConfirmations(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)
	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)

	got, err := f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{
		Version:   0,
		Values:    map[string]string{"charges[0].amount": "200000", "charges[2].name": "Implementation Fee"},
		Confirmed: []string{"charges[1].name"},
	})
	require.NoError(t, err)
	require.Equal(t, 1, got.Version)
	require.Equal(t, []string{"charges[0].amount"}, got.Edited, "a value saved unchanged is not an edit")
	require.Equal(t, []string{"charges[1].name"}, got.Confirmed)
	require.Equal(t, "200000", got.Result.Charges[0].Amount.Value)
	require.Equal(t, 9, got.Result.Charges[0].Amount.Page, "an edited term keeps where it was found")
	require.Equal(t, "50000.00", got.Result.Derived.InvoiceSchedules[0].AmountPerInvoice)
	require.Equal(t, before.Result.ToCheck.Charges-1, got.Result.ToCheck.Charges)

	reloaded, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, got, reloaded)

	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	var out extraction.Extraction
	require.NoError(t, json.Unmarshal(stored.Extraction(), &out))
	require.Equal(t, "184000", out.Result.Charges[0].Amount.Value, "the extraction is never changed")
	require.JSONEq(t, `{"values":{"charges[0].amount":"200000"},"confirmed":["charges[1].name"]}`, string(stored.Review()),
		"only the changes are stored")

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 1, Values: map[string]string{"charges[0].amount": "184000"}})
	require.NoError(t, err)
	require.Empty(t, got.Edited, "setting the extracted value back undoes the edit")
	stored, err = f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.JSONEq(t, `{"confirmed":["charges[1].name"]}`, string(stored.Review()))
}

func TestSaveReviewStep_UnchangedValueIsNotRevalidated(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.extractor.out.Result.Credits[0].Expiry.Value = "end of January 2027"
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"credits[0].expiry": "end of January 2027"}})
	require.NoError(t, err)
	require.Empty(t, got.Edited)

	_, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 1, Values: map[string]string{"credits[0].expiry": "late January"}})
	require.True(t, ierr.IsValidation(err), "a changed value must be a date, got %v", err)
}

func TestSaveReviewStep_ConfirmedIsReplacedPerStep(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	_, err := f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 0, Confirmed: []string{"billing.currency"}})
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 1, Confirmed: []string{"charges[1].name"}})
	require.NoError(t, err)
	got, err := f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 2, Confirmed: []string{}})
	require.NoError(t, err)
	require.Equal(t, []string{"billing.currency"}, got.Confirmed)

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 3})
	require.NoError(t, err)
	require.Equal(t, []string{"billing.currency"}, got.Confirmed, "omitting confirmed keeps it")
}

func TestSaveReviewStep_StaleVersionConflicts(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)
	req := &dto.SaveContractReviewRequest{Version: 0, Values: map[string]string{"term.term_months": "24"}}

	unsaved, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, stepTerms, req)
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, stepTerms, req)
	require.True(t, ierr.IsVersionConflict(err), "got %v", err)

	f.svc.contracts = &laggingContracts{InMemoryContractStore: f.contracts, snapshot: unsaved}
	_, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 1, Confirmed: []string{"charges[1].name"}})
	require.True(t, ierr.IsVersionConflict(err), "a read from before the last save must not build the next one, got %v", err)
	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.JSONEq(t, `{"values":{"term.term_months":"24"}}`, string(stored.Review()), "the saved step is kept")
}

type laggingContracts struct {
	*testutil.InMemoryContractStore
	snapshot *domainContract.Contract
}

func (l *laggingContracts) GetByID(context.Context, string) (*domainContract.Contract, error) {
	return l.snapshot, nil
}

func TestSaveReviewStep_AddAndRemoveCharges(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{AddCharges: []string{"recurring_fixed"}})
	require.NoError(t, err)
	require.Len(t, got.Result.Charges, 4, "an added charge goes after the extracted ones")
	added := got.Result.Charges[3]
	require.True(t, added.Added)
	require.Equal(t, "recurring_fixed", added.Kind)
	require.False(t, added.Amount.IsSet())
	require.Contains(t, got.ProductMatches, "charges[3]")

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 1,
		Values: map[string]string{"charges[3].name": "Support", "charges[3].amount": "1200", "charges[3].amount_period": "ANNUAL"}})
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 2,
		Values: map[string]string{"charges[3].billing_period": "MONTHLY"}})
	require.NoError(t, err)
	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Support", before.Result.Charges[3].Name.Value)
	require.Equal(t, []int{0, 3}, scheduleIndexes(before.Result.Derived.InvoiceSchedules))
	require.Equal(t, "100.00", before.Result.Derived.InvoiceSchedules[1].AmountPerInvoice)

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 3, RemovedCharges: []string{"charges[0]"}})
	require.NoError(t, err)
	require.True(t, got.Result.Charges[0].Removed, "a removed charge keeps its place")
	require.Equal(t, "Support", got.Result.Charges[3].Name.Value)
	require.NotContains(t, got.ProductMatches, "charges[0]")
	require.Equal(t, []int{3}, scheduleIndexes(got.Result.Derived.InvoiceSchedules), "a removed charge is not invoiced")
	require.Less(t, got.Result.ToCheck.Charges, before.Result.ToCheck.Charges, "a removed charge has nothing to check")

	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.JSONEq(t, `{"values":{"charges[3].name":"Support","charges[3].amount":"1200","charges[3].amount_period":"ANNUAL","charges[3].billing_period":"MONTHLY"},"added_charges":["recurring_fixed"],"removed_charges":["charges[0]"]}`, string(stored.Review()))

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Version: 4, RemovedCharges: []string{}})
	require.NoError(t, err)
	require.False(t, got.Result.Charges[0].Removed, "an empty list restores every charge")
	require.Len(t, got.Result.Charges, 4)
}

func TestSaveReviewStep_Promises(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []dto.ContractReviewPromise{
		{Name: "Platform Fee", Source: "charges[0]", ProductName: "Platform Fee", Value: "184000", Kind: promiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"},
		{Name: "API calls", Source: "charges[1]", ProductName: "API calls", Value: "", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDuration: 6, ServiceDurationUnit: "month"},
		{Name: "Implementation services", Source: "charges[2]", ProductName: "Implementation Fee", Value: "12000", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-12-15"},
	}, got.Promises, "one promise per charge, valued over the 12-month term, over the charge's own period or months")
	require.Equal(t, got.Promises, got.SuggestedPromises)
	require.Equal(t, 1, got.Result.ToCheck.Promises, "a charge with no amount is unknown, not waived, even when the others add up")

	got, err = f.svc.SaveReviewStep(ctx, id, stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[1].amount": "0"}})
	require.NoError(t, err)
	require.Equal(t, "0", got.Promises[1].Value)
	require.Zero(t, got.Result.ToCheck.Promises, "the promises add up to the contract value")

	got, err = f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 1, Values: map[string]string{"contract_value": "200000"}})
	require.NoError(t, err)
	require.Equal(t, 1, got.Result.ToCheck.Promises, "a contract value the promises fall short of")

	promises := []dto.ContractReviewPromise{
		{Name: "Platform licence", ProductName: "Platform", Value: "150000", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDuration: 365, ServiceDurationUnit: "day"},
		{ProductName: "Usage bank", Value: "50000", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"},
	}
	got, err = f.svc.SaveReviewStep(ctx, id, stepPromises, &dto.SaveContractReviewRequest{Version: 2, Promises: promises})
	require.NoError(t, err)
	require.Equal(t, promises, got.Promises)
	require.Len(t, got.SuggestedPromises, 3, "suggestions stay after a save")
	require.Zero(t, got.Result.ToCheck.Promises)

	got, err = f.svc.SaveReviewStep(ctx, id, stepPromises, &dto.SaveContractReviewRequest{Version: 3, Promises: []dto.ContractReviewPromise{}})
	require.NoError(t, err)
	require.Empty(t, got.Promises, "an empty list removes every promise")
	require.Equal(t, 1, got.Result.ToCheck.Promises)
}

func scheduleIndexes(schedules []extraction.InvoiceSchedule) []int {
	out := []int{}
	for _, s := range schedules {
		out = append(out, s.ChargeIndex)
	}
	return out
}

func TestSaveReviewStep_Rejects(t *testing.T) {
	tests := []struct {
		name string
		step string
		req  *dto.SaveContractReviewRequest
	}{
		{"unknown step", "review", &dto.SaveContractReviewRequest{}},
		{"term of another step", stepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"term.term_months": "24"}}},
		{"unknown path", stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[9].amount": "1"}}},
		{"confirmed term of another step", stepCharges, &dto.SaveContractReviewRequest{Confirmed: []string{"customer.legal_name"}}},
		{"bad date", stepTerms, &dto.SaveContractReviewRequest{Values: map[string]string{"term.effective_date": "Nov 1"}}},
		{"bad currency", stepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"billing.currency": "usd"}}},
		{"bad billing timing", stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[1].billing_timing": "monthly"}}},
		{"currency on the charges step", stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"billing.currency": "EUR"}}},
		{"contract type on the customer step", stepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}}},
		{"contract type on the charges step", stepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}}},
		{"unknown contract type", stepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "addendum"}}},
		{"customer on the charges step", stepCharges, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: reviewChoiceNew}}},
		{"existing customer without id", stepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: reviewChoiceExisting}}},
		{"existing customer not found", stepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: reviewChoiceExisting, CustomerID: "cust_missing"}}},
		{"new customer with id", stepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: reviewChoiceNew, CustomerID: "cust_nw"}}},
		{"unknown choice", stepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: "maybe"}}},
		{"products on the overview step", stepOverview, productReq("charges[0]", reviewChoiceNew, "")},
		{"product for a charge past the last", stepCharges, productReq("charges[3]", reviewChoiceNew, "")},
		{"product for a term path", stepCharges, productReq("charges[0].name", reviewChoiceNew, "")},
		{"product for a padded index", stepCharges, productReq("charges[01]", reviewChoiceNew, "")},
		{"existing product without id", stepCharges, productReq("charges[0]", reviewChoiceExisting, "")},
		{"existing product not found", stepCharges, productReq("charges[0]", reviewChoiceExisting, "prod_missing")},
		{"archived product", stepCharges, productReq("charges[2]", reviewChoiceExisting, "prod_impl_old")},
		{"new product with id", stepCharges, productReq("charges[0]", reviewChoiceNew, "prod_platform")},
		{"unknown product choice", stepCharges, productReq("charges[0]", "maybe", "")},
		{"charge added on the overview step", stepOverview, &dto.SaveContractReviewRequest{AddCharges: []string{"recurring_fixed"}}},
		{"usage charge added", stepCharges, &dto.SaveContractReviewRequest{AddCharges: []string{"usage"}}},
		{"charge removed on the overview step", stepOverview, &dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[0]"}}},
		{"unknown charge removed", stepCharges, &dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[9]"}}},
		{"promises on the charges step", stepCharges, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise without a product", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise with a negative value", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "-1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise for a missing product", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductID: "prod_missing", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise of an unknown kind", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: "usage", Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"straight-line promise without an end", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01"}}}},
		{"promise ending before it starts", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2026-10-01"}}}},
		{"straight-line promise without a start", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceEnd: "2027-10-31"}}}},
		{"straight-line promise with a delivery date", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31", DeliveryDate: "2026-11-01"}}}},
		{"point-in-time promise without a delivery date", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time"}}}},
		{"straight-line promise with a duration and a period", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDuration: 1, ServiceDurationUnit: "year", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"}}}},
		{"straight-line promise over too many years", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDuration: 11, ServiceDurationUnit: "year"}}}},
		{"straight-line promise with a duration but no unit", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDuration: 12}}}},
		{"straight-line promise with a unit but no duration", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "straight_line", ServiceDurationUnit: "month"}}}},
		{"point-in-time promise with a duration", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceDuration: 1, ServiceDurationUnit: "year"}}}},
		{"point-in-time promise with a service start", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceStart: "2026-11-01"}}}},
		{"point-in-time promise with an end", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceEnd: "2026-12-01"}}}},
		{"promise from a charge past the last", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Source: "charges[3]", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise from a malformed charge path", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Source: "charge 1", Value: "1", Kind: promiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise of an unknown recognition", stepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: promiseKindFixed, Recognition: "ratable", DeliveryDate: "2026-11-01"}}}},
		{"contract value that is not a number", stepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_value": "196k"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			seedCustomers(t, ctx, f.customers)
			seedProducts(t, ctx, f.products)
			id := extractedContract(t, ctx, f)

			_, err := f.svc.SaveReviewStep(ctx, id, tt.step, tt.req)
			require.True(t, ierr.IsValidation(err), "got %v", err)

			got, err := f.svc.GetReview(ctx, id)
			require.NoError(t, err)
			require.Equal(t, 0, got.Version, "nothing is saved")
		})
	}
}

func TestSaveReviewStep_CustomerDecisionSettlesAPossibleMatch(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	f.matcher.result = &customermatch.MatchResult{
		BestCustomerID: "cust_nw",
		Candidates:     []customermatch.Candidate{candidate("cust_nw", 80, customermatch.EvidenceNameVariant), candidate("cust_nw_eu", 75, customermatch.EvidenceNameVariant)},
	}
	id := extractedContract(t, ctx, f)
	require.NoError(t, f.svc.MatchCustomer(ctx, id))

	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, CustomerMatchPossible, before.Result.CustomerMatch.Status)

	got, err := f.svc.SaveReviewStep(ctx, id, stepCustomer, &dto.SaveContractReviewRequest{
		Customer: &dto.ContractReviewCustomer{Choice: reviewChoiceExisting, CustomerID: "cust_nw"},
	})
	require.NoError(t, err)
	require.Equal(t, &dto.ContractReviewCustomer{Choice: reviewChoiceExisting, CustomerID: "cust_nw"}, got.Customer)
	require.Equal(t, before.Result.ToCheck.Customer-1, got.Result.ToCheck.Customer)
	require.Equal(t, before.Result.ToCheck.Total-1, got.Result.ToCheck.Total)
}

func TestReview_SurvivesALaterMatch(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.matcher.result = &customermatch.MatchResult{Candidates: []customermatch.Candidate{}}
	id := extractedContract(t, ctx, f)

	_, err := f.svc.SaveReviewStep(ctx, id, stepTerms, &dto.SaveContractReviewRequest{Values: map[string]string{"term.term_months": "24"}})
	require.NoError(t, err)
	matchRead, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 1, Values: map[string]string{"contract_name": "Northwind MSA"}})
	require.NoError(t, err)
	f.svc.contracts = &laggingContracts{InMemoryContractStore: f.contracts, snapshot: matchRead}
	require.NoError(t, f.svc.MatchCustomer(ctx, id), "the match read the contract before the rename")
	f.svc.contracts = f.contracts

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 2, got.Version)
	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Northwind MSA", stored.Name(), "a later match keeps the reviewer's name")
	require.Equal(t, "24", got.Result.Term.TermMonths.Value)
	require.Equal(t, CustomerMatchNew, got.Result.CustomerMatch.Status, "the review shows the latest match")
}

func TestSaveReviewStep_NamesTheContract(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)
	name := func() string {
		stored, err := f.contracts.GetByID(ctx, id)
		require.NoError(t, err)
		return stored.Name()
	}
	require.Equal(t, "Northwind Health · Order Form · Nov 2026", name())

	_, err := f.svc.SaveReviewStep(ctx, id, stepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.legal_name": "Northwind Labs LLC"}})
	require.NoError(t, err)
	require.Equal(t, "Northwind Labs · Order Form · Nov 2026", name(), "a correction renames the contract")

	got, err := f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 1, Values: map[string]string{"contract_name": " Northwind MSA "}})
	require.NoError(t, err)
	require.Equal(t, "Northwind MSA", name())
	require.Equal(t, " Northwind MSA ", got.Result.ContractName.Value)

	_, err = f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 2, Values: map[string]string{"contract_name": ""}})
	require.NoError(t, err)
	require.Equal(t, "Northwind Labs · Order Form · Nov 2026", name(), "clearing the name goes back to the suggestion")
}

func TestGetReview_BeforeExtraction(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)

	_, err = f.svc.GetReview(ctx, c.ID())
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
}

func productReq(path, choice, productID string) *dto.SaveContractReviewRequest {
	return &dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{path: {Choice: choice, ProductID: productID}}}
}

func TestSaveReviewStep_ContractType(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}})
	require.NoError(t, err)
	require.Equal(t, "renewal", got.Result.ContractType.Value)
	require.Equal(t, []string{"contract_type"}, got.Edited)

	got, err = f.svc.SaveReviewStep(ctx, id, stepOverview, &dto.SaveContractReviewRequest{Version: 1, Confirmed: []string{"contract_type"}})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_type"}, got.Confirmed)
}
