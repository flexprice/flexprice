package contract

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGetReview_StartsFromTheExtraction(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got.Edited)
	require.Empty(t, got.Confirmed)
	require.Nil(t, got.Customer)
	require.Equal(t, northwind().Charges[0].Amount.Value, got.Result.Charges[0].Amount.Value)
	require.Equal(t, "2027-10-31", got.Result.Derived.EndDate.Value)

	require.Equal(t, map[string]dto.ContractReviewProduct{"charges[0]": newImplementation, "charges[1]": newImplementation, "charges[2]": newImplementation}, got.Products, "the catalog is empty, so each is a new product")
}

func TestSaveReviewStep_EditsAndConfirmations(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{
		Values:    map[string]string{"charges[0].amount": "200000", "charges[2].name": "Implementation Fee"},
		Confirmed: []string{"charges[1].name"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"charges[0].amount"}, got.Edited, "a value saved unchanged is not an edit")
	require.Equal(t, []string{"charges[1].name"}, got.Confirmed)
	require.Equal(t, "200000", got.Result.Charges[0].Amount.Value)
	require.Equal(t, 9, got.Result.Charges[0].Amount.Page, "an edited term keeps where it was found")
	require.Equal(t, "50000.00", got.Result.Derived.InvoiceSchedules[0].AmountPerInvoice)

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

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].amount": "184000"}})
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

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"credits[0].expiry": "end of January 2027"}})
	require.NoError(t, err)
	require.Empty(t, got.Edited)

	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"credits[0].expiry": "late January"}})
	require.True(t, ierr.IsValidation(err), "a changed value must be a date, got %v", err)
}

func TestSaveReviewStep_ConfirmedAdds(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	want := []string{}
	for _, save := range []struct {
		step types.ContractReviewStep
		path string
	}{
		{types.ContractReviewStepCustomer, "customer.legal_name"},
		{types.ContractReviewStepOverview, "billing.currency"},
		{types.ContractReviewStepOverview, "term.term_months"},
		{types.ContractReviewStepProducts, "charges[1].name"},
		{types.ContractReviewStepCharges, "charges[2].amount"},
		{types.ContractReviewStepRevenue, "charges[2].delivery_date"},
	} {
		got, err := f.svc.SaveReviewStep(ctx, id, save.step, &dto.SaveContractReviewRequest{Confirmed: []string{save.path}})
		require.NoError(t, err, save.path)
		want = append(want, save.path)
		require.ElementsMatch(t, want, got.Confirmed, "%s keeps what the other steps confirmed", save.step)
	}

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Confirmed: []string{"charges[2].amount"}})
	require.NoError(t, err)
	require.ElementsMatch(t, want, got.Confirmed, "confirming again adds nothing")
}

func TestSaveReviewStep_FourStages(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	id := extractedContract(t, ctx, f)

	values := map[types.ContractReviewStep]map[string]string{
		types.ContractReviewStepOverview: {
			"contract_type": "renewal", "contract_name": "Northwind MSA", "contract_value": "200000", "billing.currency": "EUR",
			"customer.legal_name": "Northwind Labs", "customer.address_city": "Berlin", "customer.address_country": "DE", "customer.billing_email": "ap@example.com",
			"term.signed_date": "2026-10-01", "term.effective_date": "2026-12-01", "term.term_months": "24",
		},
		types.ContractReviewStepProducts:  {"charges[0].name": "Platform", "charges[0].amount": "190000", "charges[0].list_amount": "200000", "charges[0].amount_period": "MONTHLY"},
		types.ContractReviewStepInvoicing: {"charges[0].billing_period": "MONTHLY", "charges[0].billing_timing": "arrears", "billing.payment_terms": "45 NET"},
		types.ContractReviewStepRevenue:   {"charges[0].service_start": "2026-12-01", "charges[0].service_end": "2027-11-30", "charges[1].service_months": "9", "charges[2].delivery_date": "2027-01-10"},
	}
	edited := []string{}
	for step, saved := range values {
		_, err := f.svc.SaveReviewStep(ctx, id, step, &dto.SaveContractReviewRequest{Values: saved})
		require.NoError(t, err, step)
		for path := range saved {
			edited = append(edited, path)
			for other := range values {
				if other == step {
					continue
				}
				_, err := f.svc.SaveReviewStep(ctx, id, other, &dto.SaveContractReviewRequest{Confirmed: []string{path}})
				require.True(t, ierr.IsValidation(err), "%s on %s: got %v", path, other, err)
			}
		}
	}

	_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_nw"}})
	require.NoError(t, err)
	products := map[string]dto.ContractReviewProduct{"charges[0]": {Choice: types.ContractReviewChoiceNew, Name: "Northwind Platform"}}
	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{
		Products: products, AddCharges: []types.ContractChargeKind{types.ContractChargeKindOneTime}, RemovedCharges: []string{"charges[1]"}})
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{
		{Source: "charges[0]", Value: "200000", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2027-01-10"}}})
	require.NoError(t, err)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.ElementsMatch(t, edited, got.Edited)
	require.Equal(t, "cust_nw", got.Customer.CustomerID)
	products["charges[2]"] = newImplementation
	require.Equal(t, products, got.Products, "a new product keeps its name, and one that matches nothing is new")
	require.Len(t, got.Result.Charges, 4)
	require.True(t, got.Result.Charges[1].Removed)
	require.Len(t, got.Revenue, 3, "one line per product that is not removed")
	require.Equal(t, dto.ContractReviewPromise{Name: "Northwind Platform", Source: "charges[0]", ProductName: "Northwind Platform", Value: "200000",
		Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2027-01-10", FirstDay: "2027-01-10", LastDay: "2027-01-10"}, got.Revenue[0])
}

func TestSaveReviewStep_RevenueFollowsTheServiceStart(t *testing.T) {
	straightLine := func(change dto.ContractReviewPromise) dto.ContractReviewPromise {
		change.Recognition = types.RecognitionMethodStraightLine
		return change
	}
	year := straightLine(dto.ContractReviewPromise{ServiceDuration: 1, ServiceDurationUnit: types.ContractServiceDurationYear})
	tests := []struct {
		name   string
		values map[string]string
		want   dto.ContractReviewPromise
		days   string // the first and last day
	}{
		{"no start", map[string]string{"charges[0].service_start": ""}, year, "2026-11-01 2027-10-31"},
		{"the contract's own start", nil, year, "2026-11-01 2027-10-31"},
		{"no contract start", map[string]string{"charges[0].service_start": "", "term.effective_date": ""}, year, " "},
		{"its own dates and no contract start", map[string]string{"charges[0].service_start": "2026-12-01", "charges[0].service_months": "3", "term.effective_date": ""},
			straightLine(dto.ContractReviewPromise{ServiceStart: "2026-12-01", ServiceEnd: "2027-02-28"}), "2026-12-01 2027-02-28"},
		{"a later start", map[string]string{"charges[0].service_start": "2026-12-01"},
			straightLine(dto.ContractReviewPromise{ServiceStart: "2026-12-01", ServiceEnd: "2027-10-31"}), "2026-12-01 2027-10-31"},
		{"a later start with months", map[string]string{"charges[0].service_start": "2026-12-01", "charges[0].service_months": "3"},
			straightLine(dto.ContractReviewPromise{ServiceStart: "2026-12-01", ServiceEnd: "2027-02-28"}), "2026-12-01 2027-02-28"},
		{"a recurring charge priced for one time", map[string]string{"charges[0].amount_period": "ONETIME", "charges[0].delivery_date": "2026-12-15"},
			dto.ContractReviewPromise{Recognition: types.RecognitionMethodPointInTime, DeliveryDate: "2026-12-15"}, "2026-12-15 2026-12-15"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			f.extractor.out.Result.Charges[0].ServiceEnd = missing()
			id := extractedContract(t, ctx, f)
			for path, value := range tt.values {
				save(ctx, t, f, id, values(f.svc.stepFor(path), map[string]string{path: value}))
			}
			got, err := f.svc.GetReview(ctx, id)
			require.NoError(t, err)
			require.Equal(t, tt.want, f.svc.revenueTiming(got.Revenue[0]))
			require.Equal(t, tt.days, got.Revenue[0].FirstDay+" "+got.Revenue[0].LastDay)
		})
	}
}

func TestSaveReviewStep_RevenueKeepsOnlyChanges(t *testing.T) {
	platform := dto.ContractReviewPromise{Source: "charges[0]", Value: "184000.00", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"}
	tests := []struct {
		name       string
		change     func(p *dto.ContractReviewPromise)
		wantStored map[string]dto.ContractReviewPromise
		// wantValue is the line's amount after the price goes from 184,000 to 200,000.
		wantValue string
	}{
		{name: "unchanged line", change: func(*dto.ContractReviewPromise) {}, wantValue: "200000"},
		{name: "nothing sent but the product", change: func(p *dto.ContractReviewPromise) { *p = dto.ContractReviewPromise{Source: p.Source} }, wantValue: "200000"},
		{name: "only the dates changed", change: func(p *dto.ContractReviewPromise) { p.ServiceEnd = "2027-04-30" }, wantValue: "200000",
			wantStored: map[string]dto.ContractReviewPromise{"charges[0]": {Source: "charges[0]", Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-04-30"}}},
		{name: "only the amount changed", change: func(p *dto.ContractReviewPromise) { p.Value = "100000" }, wantValue: "100000",
			wantStored: map[string]dto.ContractReviewPromise{"charges[0]": {Source: "charges[0]", Kind: types.ContractPromiseKindFixed, Value: "100000"}}},
		{name: "as invoiced drops the dates and the amount", wantValue: "200000",
			change: func(p *dto.ContractReviewPromise) {
				p.Recognition, p.Value = types.RecognitionMethodAsInvoiced, "100000"
			},
			wantStored: map[string]dto.ContractReviewPromise{"charges[0]": {Source: "charges[0]", Recognition: types.RecognitionMethodAsInvoiced}}},
		{name: "amount cleared", change: func(p *dto.ContractReviewPromise) { p.Value = "" }, wantValue: "",
			wantStored: map[string]dto.ContractReviewPromise{"charges[0]": {Source: "charges[0]", Kind: types.ContractPromiseKindFixed}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			id := extractedContract(t, ctx, f)
			line := platform
			tt.change(&line)
			_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{line}})
			require.NoError(t, err)

			stored, err := f.contracts.GetByID(ctx, id)
			require.NoError(t, err)
			var doc reviewDoc
			require.NoError(t, json.Unmarshal(stored.Review(), &doc))
			require.Equal(t, tt.wantStored, doc.Revenue)
			require.Nil(t, doc.Promises)

			got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].amount": "200000"}})
			require.NoError(t, err)
			require.Equal(t, tt.wantValue, got.Revenue[0].Value)
			require.Equal(t, "200000", got.SuggestedPromises[0].Value)
		})
	}
}

func TestSaveReviewStep_RefusedOnceCreated(t *testing.T) {
	tests := []struct {
		name   string
		create func(t *testing.T, ctx context.Context, f *ingestFixture, id string)
	}{
		{"active contract", func(t *testing.T, ctx context.Context, f *ingestFixture, id string) {
			stored, err := f.contracts.GetByID(ctx, id)
			require.NoError(t, err)
			require.NoError(t, f.contracts.Update(ctx, domainContract.NewBuilder(stored).WithContractStatus(types.ContractStatusActive).Build()))
		}},
		{"draft whose activation failed", func(t *testing.T, ctx context.Context, f *ingestFixture, id string) {
			require.NoError(t, f.contracts.CreateAssociation(ctx, domainContract.NewAssociationBuilder(nil).
				WithContractID(id).WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			id := extractedContract(t, ctx, f)
			_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].amount": "190000"}})
			require.NoError(t, err)
			tt.create(t, ctx, f, id)
			before, err := f.contracts.GetByID(ctx, id)
			require.NoError(t, err)

			_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_name": "Changed"}})
			require.True(t, ierr.IsInvalidOperation(err), "got %v", err)

			after, err := f.contracts.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, string(before.Review()), string(after.Review()))
			require.Equal(t, before.Name(), after.Name())
			_, err = f.svc.GetReview(ctx, id)
			require.NoError(t, err, "Summary still reads the review")
		})
	}
}

func TestSaveReviewStep_AddressAndListAmount(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{
		"customer.address_line2": "Suite 4", "customer.address_city": "Berlin", "customer.address_country": "DE",
		"customer.billing_address": "9 Pier Road, Tacoma", "customer.primary_contact": "Dana"}, Confirmed: []string{"customer.billing_address"}})
	require.NoError(t, err, "the current portal saves and confirms the one-line address and the contact")
	require.Equal(t, "1200 Harbor Boulevard", got.Result.Customer.Line1.Value)
	require.Equal(t, "Suite 4", got.Result.Customer.Line2.Value)
	require.Equal(t, "Berlin", got.Result.Customer.City.Value)
	require.Equal(t, "DE", got.Result.Customer.Country.Value)
	require.Equal(t, "9 Pier Road, Tacoma", got.Result.Customer.BillingAddress.Value)
	require.Equal(t, "Dana", got.Result.Customer.PrimaryContact.Value)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].list_amount": "200000"}})
	require.NoError(t, err)
	require.Equal(t, "200000", got.Result.Charges[0].ListAmount.Value)
	require.Equal(t, "184000", got.Result.Charges[0].Amount.Value)
}

func TestSaveReviewStep_WaivedFollowsThePrice(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	charges := f.extractor.out.Result.Charges
	charges[1].Amount, charges[1].Waived = read("0", 95, 9, "Setup fee: waived"), true
	charges[2].Amount = read("0", 95, 9, "$0")
	id := extractedContract(t, ctx, f)

	steps := []struct {
		name   string
		values map[string]string
		want   []bool
	}{
		{"name and terms edited", map[string]string{"charges[1].name": "Onboarding", "charges[1].billing_period": "MONTHLY", "charges[1].list_amount": "900"}, []bool{false, true, false}},
		{"price set", map[string]string{"charges[1].amount": "500"}, []bool{false, false, false}},
		{"name edited while priced", map[string]string{"charges[1].name": "Setup"}, []bool{false, false, false}},
		{"price back to zero", map[string]string{"charges[1].amount": "0.00"}, []bool{false, true, false}},
		{"zero on a charge never waived", map[string]string{"charges[0].amount": "0"}, []bool{false, true, false}},
	}
	for _, step := range steps {
		_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: step.values})
		require.NoError(t, err, step.name)
		got, err := f.svc.GetReview(ctx, id)
		require.NoError(t, err, step.name)
		require.Equal(t, step.want, []bool{got.Result.Charges[0].Waived, got.Result.Charges[1].Waived, got.Result.Charges[2].Waived}, step.name)
	}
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

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{AddCharges: []types.ContractChargeKind{types.ContractChargeKindRecurringFixed}})
	require.NoError(t, err)
	require.Len(t, got.Result.Charges, 4, "an added charge goes after the extracted ones")
	added := got.Result.Charges[3]
	require.True(t, added.Added)
	require.Equal(t, types.ContractChargeKindRecurringFixed, added.Kind)
	require.False(t, added.Amount.IsSet())
	require.Contains(t, got.ProductMatches, "charges[3]")

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{
		Values: map[string]string{"charges[3].name": "Support", "charges[3].amount": "1200", "charges[3].amount_period": "ANNUAL"}})
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{
		Values: map[string]string{"charges[3].billing_period": "MONTHLY"}})
	require.NoError(t, err)
	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Support", before.Result.Charges[3].Name.Value)
	require.Subset(t, before.Edited, []string{"charges[3].name", "charges[3].amount", "charges[3].billing_period"}, "terms set on an added charge are edits")
	require.Equal(t, []int{0, 3}, scheduleIndexes(before.Result.Derived.InvoiceSchedules))
	require.Equal(t, "100.00", before.Result.Derived.InvoiceSchedules[1].AmountPerInvoice)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[0]"}})
	require.NoError(t, err)
	require.True(t, got.Result.Charges[0].Removed, "a removed charge keeps its place")
	require.Equal(t, "Support", got.Result.Charges[3].Name.Value)
	require.NotContains(t, got.ProductMatches, "charges[0]")
	require.Equal(t, []int{3}, scheduleIndexes(got.Result.Derived.InvoiceSchedules), "a removed charge is not invoiced")

	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.JSONEq(t, `{"values":{"charges[3].name":"Support","charges[3].amount":"1200","charges[3].amount_period":"ANNUAL","charges[3].billing_period":"MONTHLY"},"added_charges":["recurring_fixed"],"removed_charges":["charges[0]"]}`, string(stored.Review()))

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{RemovedCharges: []string{}})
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
		{Name: "Platform Fee", Source: "charges[0]", ProductName: "Platform Fee", Value: "184000", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"},
		{Name: "API calls", Source: "charges[1]", ProductName: "API calls", Value: "", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 6, ServiceDurationUnit: "month"},
		{Name: "Implementation services", Source: "charges[2]", ProductName: "Implementation Fee", Value: "12000", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-12-15"},
	}, got.Promises, "one promise per charge, valued over the 12-month term, over the charge's own period or months")
	require.Equal(t, got.Promises, got.SuggestedPromises)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[1].amount": "0"}})
	require.NoError(t, err)
	require.Equal(t, "0", got.Promises[1].Value)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_value": "200000"}})
	require.NoError(t, err)

	promises := []dto.ContractReviewPromise{
		{Name: "Platform licence", ProductName: "Platform", Value: "150000", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 365, ServiceDurationUnit: "day"},
		{ProductName: "Usage bank", Value: "50000", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"},
	}
	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: promises})
	require.NoError(t, err)
	require.Equal(t, promises, got.Promises)
	require.Len(t, got.SuggestedPromises, 3, "suggestions stay after a save")

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{}})
	require.NoError(t, err)
	require.Empty(t, got.Promises, "an empty list removes every promise")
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
		step types.ContractReviewStep
		req  *dto.SaveContractReviewRequest
	}{
		{"unknown step", "review", &dto.SaveContractReviewRequest{}},
		{"term of another step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"term.term_months": "24"}}},
		{"joined address on the overview step", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.billing_address": "1 Main St"}}},
		{"unknown path", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[9].amount": "1"}}},
		{"confirmed term of another step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Confirmed: []string{"customer.legal_name"}}},
		{"bad date", types.ContractReviewStepTerms, &dto.SaveContractReviewRequest{Values: map[string]string{"term.effective_date": "Nov 1"}}},
		{"bad currency", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"billing.currency": "usd"}}},
		{"bad billing timing", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[1].billing_timing": "monthly"}}},
		{"country name", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.address_country": "Germany"}}},
		{"three-letter country", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.address_country": "DEU"}}},
		{"country customer creation refuses", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.address_country": "UK"}}},
		{"region code that is not an ISO country", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.address_country": "AC"}}},
		{"address on the products step", types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.address_city": "Berlin"}}},
		{"list amount that is not a number", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].list_amount": "200k"}}},
		{"currency on the charges step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"billing.currency": "EUR"}}},
		{"contract type on the customer step", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}}},
		{"contract type on the charges step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}}},
		{"unknown contract type", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "addendum"}}},
		{"customer on the charges step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceNew}}},
		{"existing customer without id", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting}}},
		{"existing customer not found", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_missing"}}},
		{"new customer with id", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceNew, CustomerID: "cust_nw"}}},
		{"unknown choice", types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: "maybe"}}},
		{"customer on the products step", types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceNew}}},
		{"products on the invoicing step", types.ContractReviewStepInvoicing, productReq("charges[0]", types.ContractReviewChoiceNew, "")},
		{"charge added on the revenue step", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{AddCharges: []types.ContractChargeKind{types.ContractChargeKindRecurringFixed}}},
		{"revenue line of no product", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Value: "1", Kind: types.ContractPromiseKindFixed}}}},
		{"revenue line of an unknown product", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Source: "charges[9]"}}}},
		{"revenue amount that is not a number", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Source: "charges[0]", Value: "1k"}}}},
		{"revenue date that is not a date", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Source: "charges[0]", Recognition: "point_in_time", DeliveryDate: "Nov 1"}}}},
		{"revenue duration of eleven years", types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Source: "charges[0]", Recognition: "straight_line", ServiceDuration: 11, ServiceDurationUnit: types.ContractServiceDurationYear}}}},
		{"promises on the invoicing step", types.ContractReviewStepInvoicing, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"products on the overview step", types.ContractReviewStepOverview, productReq("charges[0]", types.ContractReviewChoiceNew, "")},
		{"product for a charge past the last", types.ContractReviewStepCharges, productReq("charges[3]", types.ContractReviewChoiceNew, "")},
		{"product for a term path", types.ContractReviewStepCharges, productReq("charges[0].name", types.ContractReviewChoiceNew, "")},
		{"product for a padded index", types.ContractReviewStepCharges, productReq("charges[01]", types.ContractReviewChoiceNew, "")},
		{"existing product without id", types.ContractReviewStepCharges, productReq("charges[0]", types.ContractReviewChoiceExisting, "")},
		{"existing product not found", types.ContractReviewStepCharges, productReq("charges[0]", types.ContractReviewChoiceExisting, "prod_missing")},
		{"archived product", types.ContractReviewStepCharges, productReq("charges[2]", types.ContractReviewChoiceExisting, "prod_impl_old")},
		{"new product with id", types.ContractReviewStepCharges, productReq("charges[0]", types.ContractReviewChoiceNew, "prod_platform")},
		{"unknown product choice", types.ContractReviewStepCharges, productReq("charges[0]", "maybe", "")},
		{"charge added on the overview step", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{AddCharges: []types.ContractChargeKind{types.ContractChargeKindRecurringFixed}}},
		{"usage charge added", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{AddCharges: []types.ContractChargeKind{"usage"}}},
		{"charge removed on the overview step", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[0]"}}},
		{"unknown charge removed", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[9]"}}},
		{"promises on the charges step", types.ContractReviewStepCharges, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise without a product", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise with a negative value", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "-1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise for a missing product", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductID: "prod_missing", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise of an unknown kind", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: "usage", Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"straight-line promise without an end", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01"}}}},
		{"promise ending before it starts", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2026-10-01"}}}},
		{"straight-line promise without a start", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceEnd: "2027-10-31"}}}},
		{"straight-line promise with a delivery date", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31", DeliveryDate: "2026-11-01"}}}},
		{"point-in-time promise without a delivery date", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time"}}}},
		{"straight-line promise with a duration and a period", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 1, ServiceDurationUnit: "year", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"}}}},
		{"straight-line promise over too many years", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 11, ServiceDurationUnit: "year"}}}},
		{"straight-line promise with a duration but no unit", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 12}}}},
		{"straight-line promise with a unit but no duration", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDurationUnit: "month"}}}},
		{"point-in-time promise with a duration", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceDuration: 1, ServiceDurationUnit: "year"}}}},
		{"point-in-time promise with a service start", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceStart: "2026-11-01"}}}},
		{"point-in-time promise with an end", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01", ServiceEnd: "2026-12-01"}}}},
		{"promise from a charge past the last", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Source: "charges[3]", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise from a malformed charge path", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Source: "charge 1", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2026-11-01"}}}},
		{"promise of an unknown recognition", types.ContractReviewStepPromises, &dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{{ProductName: "Platform", Value: "1", Kind: types.ContractPromiseKindFixed, Recognition: "ratable", DeliveryDate: "2026-11-01"}}}},
		{"contract value that is not a number", types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_value": "196k"}}},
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

			stored, err := f.contracts.GetByID(ctx, id)
			require.NoError(t, err)
			require.Nil(t, stored.Review(), "nothing is saved")
		})
	}
}

func TestSaveReviewStep_CustomerDecisionSettlesAPossibleMatch(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	f.matcher.result = &suggestion.CustomerSuggestion{
		Candidates: []*suggestion.CustomerCandidate{candidate("cust_nw", 80, customersuggestion.SignalNameVariant), candidate("cust_nw_eu", 75, customersuggestion.SignalNameVariant)},
	}
	id := extractedContract(t, ctx, f)
	require.NoError(t, f.svc.MatchCustomer(ctx, id))

	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, types.ContractCustomerMatchPossible, before.Result.CustomerMatch.Status)
	require.Equal(t, "cust_nw", before.Customer.CustomerID, "the likeliest is chosen until the reviewer decides")

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{
		Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_nw_eu"},
	})
	require.NoError(t, err)
	require.Equal(t, &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_nw_eu"}, got.Customer)
}

func TestReview_SurvivesALaterMatch(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.matcher.result = &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}
	id := extractedContract(t, ctx, f)

	_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepTerms, &dto.SaveContractReviewRequest{Values: map[string]string{"term.term_months": "24"}})
	require.NoError(t, err)
	matchRead, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_name": "Northwind MSA"}})
	require.NoError(t, err)
	f.svc.contracts = &laggingContracts{InMemoryContractStore: f.contracts, snapshot: matchRead}
	require.NoError(t, f.svc.MatchCustomer(ctx, id), "the match read the contract before the rename")
	f.svc.contracts = f.contracts

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Northwind MSA", stored.Name(), "a later match keeps the reviewer's name")
	require.Equal(t, "24", got.Result.Term.TermMonths.Value)
	require.Equal(t, types.ContractCustomerMatchNew, got.Result.CustomerMatch.Status, "the review shows the latest match")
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

	_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepCustomer, &dto.SaveContractReviewRequest{Values: map[string]string{"customer.legal_name": "Northwind Labs LLC"}})
	require.NoError(t, err)
	require.Equal(t, "Northwind Labs · Order Form · Nov 2026", name(), "a correction renames the contract")

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_name": " Northwind MSA "}})
	require.NoError(t, err)
	require.Equal(t, "Northwind MSA", name())
	require.Equal(t, " Northwind MSA ", got.Result.ContractName.Value)

	_, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_name": ""}})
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

func productReq(path string, choice types.ContractReviewChoice, productID string) *dto.SaveContractReviewRequest {
	return &dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{path: {Choice: choice, ProductID: productID}}}
}

func TestSaveReviewStep_ContractType(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_type": "renewal"}})
	require.NoError(t, err)
	require.Equal(t, "renewal", got.Result.ContractType.Value)
	require.Equal(t, []string{"contract_type"}, got.Edited)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Confirmed: []string{"contract_type"}})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_type"}, got.Confirmed)
}

func TestReviewChecks(t *testing.T) {
	f := newIngestFixture()
	svc := f.svc
	priced := func(r *extraction.Result) { r.Charges[1].Amount = read("0", 95, 9, "") }
	platform := dto.ContractReviewPromise{Name: "Platform", Value: "196000", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"}

	tests := []struct {
		name     string
		edit     func(r *extraction.Result)
		promises []dto.ContractReviewPromise
		want     []dto.ContractReviewCheck
	}{
		{name: "charges come to the contract value", edit: priced, promises: []dto.ContractReviewPromise{platform}, want: []dto.ContractReviewCheck{}},
		{name: "a charge with no amount skips the value check", edit: func(r *extraction.Result) {}, want: []dto.ContractReviewCheck{}},
		{
			name: "charges miss the contract value",
			edit: func(r *extraction.Result) { priced(r); r.ContractValue = read("200000", 95, 9, "") },
			want: []dto.ContractReviewCheck{{Step: types.ContractReviewStepCharges, Path: "contract_value", Message: "The charges come to 196000 over the term, not the contract value of 200000."}},
		},
		{
			name: "a quarterly charge in a 10-month term",
			edit: func(r *extraction.Result) { r.Term.TermMonths = read("10", 95, 3, "") },
			want: []dto.ContractReviewCheck{{Step: types.ContractReviewStepCharges, Path: "charges[0].billing_period", Message: "“Platform Fee” is invoiced every 3 months, which does not divide the 10-month term."}},
		},
		{
			name: "promises outside the term",
			edit: priced,
			promises: []dto.ContractReviewPromise{
				platform,
				{Name: "Go-live", Value: "0", Kind: types.ContractPromiseKindFixed, Recognition: "point_in_time", DeliveryDate: "2027-11-01"},
				{ProductName: "Support", Value: "0", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceDuration: 13, ServiceDurationUnit: types.ContractServiceDurationMonth},
				{ProductName: "Onboarding", Value: "0", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-10-01", ServiceEnd: "2026-12-31"},
			},
			want: []dto.ContractReviewCheck{
				{Step: types.ContractReviewStepPromises, Path: "promises[1]", Message: "“Go-live” falls outside the contract term, 2026-11-01 to 2027-10-31."},
				{Step: types.ContractReviewStepPromises, Path: "promises[2]", Message: "“Support” falls outside the contract term, 2026-11-01 to 2027-10-31."},
				{Step: types.ContractReviewStepPromises, Path: "promises[3]", Message: "“Onboarding” falls outside the contract term, 2026-11-01 to 2027-10-31."},
			},
		},
		{
			name: "a stated end date the term length contradicts",
			edit: func(r *extraction.Result) { priced(r); r.Term.EndDate = read("2027-12-31", 90, 3, "") },
			want: []dto.ContractReviewCheck{{Step: types.ContractReviewStepTerms, Path: "term.term_months", Message: "The contract states an end date of 2027-12-31, but a 12-month term from 2026-11-01 ends on 2027-10-31."}},
		},
		{name: "a stated end date the term length agrees with", edit: func(r *extraction.Result) { priced(r); r.Term.EndDate = read("2027-10-31", 90, 3, "") }, want: []dto.ContractReviewCheck{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := northwind()
			tt.edit(r)
			r.Derived = svc.derive(r)
			require.Equal(t, tt.want, svc.reviewChecks(r, tt.promises))
		})
	}
}
