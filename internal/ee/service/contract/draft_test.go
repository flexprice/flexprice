package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type reviewSave struct {
	step types.ContractReviewStep
	req  dto.SaveContractReviewRequest
}

func values(step types.ContractReviewStep, values map[string]string) reviewSave {
	return reviewSave{step, dto.SaveContractReviewRequest{Values: values}}
}

func confirm(step types.ContractReviewStep, paths ...string) reviewSave {
	return reviewSave{step, dto.SaveContractReviewRequest{Confirmed: paths}}
}

func chooseProducts(first, third dto.ContractReviewProduct) reviewSave {
	return reviewSave{types.ContractReviewStepProducts, dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{"charges[0]": first, "charges[2]": third}}}
}

func chooseCustomer(choice types.ContractReviewChoice, id string) reviewSave {
	return reviewSave{types.ContractReviewStepOverview, dto.SaveContractReviewRequest{Customer: &dto.ContractReviewCustomer{Choice: choice, CustomerID: id}}}
}

var (
	existingPlatform  = dto.ContractReviewProduct{Choice: types.ContractReviewChoiceExisting, ProductID: "prod_platform"}
	newImplementation = dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew}
)

// changeRevenue changes the platform fee's revenue line, which starts at 184,000 from 2026-11-01 to 2027-10-31.
func changeRevenue(change func(p *dto.ContractReviewPromise)) reviewSave {
	line := dto.ContractReviewPromise{Source: "charges[0]", Value: "184000", Kind: types.ContractPromiseKindFixed, Recognition: "straight_line", ServiceStart: "2026-11-01", ServiceEnd: "2027-10-31"}
	change(&line)
	return reviewSave{types.ContractReviewStepRevenue, dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{line}}}
}

// readyReview is a review with nothing left to do: a yearly platform fee on an existing product, a waived second
// charge and a one-time fee on a new product. extracted changes what Ferry read before it is stored.
func readyReview(ctx context.Context, t *testing.T, f *ingestFixture, extracted func(r *extraction.Result)) string {
	t.Helper()
	seedCustomers(t, ctx, f.customers)
	seedProducts(t, ctx, f.products)
	r := f.extractor.out.Result
	f.svc.eachTerm(r, func(_ string, term *extraction.Term) { term.Confidence = 95 })
	r.Billing.PaymentTerms.Value = "30 NET"
	r.Charges[1].Amount, r.Charges[1].Waived = read("0", 95, 9, "waived"), true
	if extracted != nil {
		extracted(r)
	}

	id := extractedContract(t, ctx, f)
	save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceExisting, "cust_nw"), chooseProducts(existingPlatform, newImplementation))
	return id
}

func save(ctx context.Context, t *testing.T, f *ingestFixture, id string, saves ...reviewSave) {
	t.Helper()
	for _, s := range saves {
		_, err := f.svc.SaveReviewStep(ctx, id, s.step, &s.req)
		require.NoError(t, err)
	}
}

func validationsOf(ctx context.Context, t *testing.T, f *ingestFixture, id string) []string {
	t.Helper()
	resp, err := f.svc.GetReviewValidations(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, resp.Validations, "an empty list, never null")
	got := []string{}
	for _, v := range resp.Validations {
		require.NotEmpty(t, v.Message)
		got = append(got, string(v.Stage)+" "+string(v.Type)+" "+v.Path)
	}
	return got
}

func draftOf(ctx context.Context, t *testing.T, f *ingestFixture, id string) *dto.CompleteDraftRequest {
	t.Helper()
	contract, out, doc, err := f.svc.loadReview(ctx, id)
	require.NoError(t, err)
	req, _, err := f.svc.buildDraft(ctx, contract, out, doc)
	require.NoError(t, err)
	return req
}

func TestGetReviewValidations(t *testing.T) {
	tests := []struct {
		name      string
		extracted func(r *extraction.Result)
		saves     []reviewSave
		after     func(t *testing.T, ctx context.Context, f *ingestFixture)
		want      []string
	}{
		{name: "a finished review has none"},

		{
			name: "chosen customer archived",
			after: func(t *testing.T, ctx context.Context, f *ingestFixture) {
				c, err := f.customers.Get(ctx, "cust_nw")
				require.NoError(t, err)
				c.Status = types.StatusArchived
				require.NoError(t, f.customers.Update(ctx, c))
			},
			want: []string{"overview invalid customer_match"},
		},
		{
			name:      "existing customer with a bad and unsure email in the contract",
			extracted: func(r *extraction.Result) { r.Customer.BillingEmail = read("not an email", 40, 4, "not an email") },
		},
		{
			name:      "new customer with a bad email",
			extracted: func(r *extraction.Result) { r.Customer.BillingEmail.Value = "not an email" },
			saves:     []reviewSave{chooseCustomer(types.ContractReviewChoiceNew, "")},
			want:      []string{"overview invalid customer.billing_email"},
		},
		{
			name:  "new customer without a name",
			saves: []reviewSave{chooseCustomer(types.ContractReviewChoiceNew, ""), values(types.ContractReviewStepOverview, map[string]string{"customer.legal_name": " "})},
			want:  []string{"overview invalid customer.legal_name"},
		},
		{
			name:      "new customer with an address too long to store",
			extracted: func(r *extraction.Result) { r.Customer.Country.Value = "United States" },
			saves: []reviewSave{chooseCustomer(types.ContractReviewChoiceNew, ""), values(types.ContractReviewStepOverview, map[string]string{
				"customer.address_line1": strings.Repeat("東", 86), "customer.address_line2": strings.Repeat("a", 256),
				"customer.address_city": strings.Repeat("a", 101), "customer.address_state": strings.Repeat("a", 101),
				"customer.address_postal_code": strings.Repeat("9", 21)})},
			want: []string{
				"overview invalid customer.address_line1", "overview invalid customer.address_line2", "overview invalid customer.address_city",
				"overview invalid customer.address_state", "overview invalid customer.address_postal_code", "overview invalid customer.address_country"},
		},
		{
			name: "new customer with the longest address that can be stored",
			saves: []reviewSave{chooseCustomer(types.ContractReviewChoiceNew, ""), values(types.ContractReviewStepOverview, map[string]string{
				"customer.address_line1": strings.Repeat("東", 85), "customer.address_line2": strings.Repeat("a", 255),
				"customer.address_city": strings.Repeat("a", 100), "customer.address_state": strings.Repeat("a", 100),
				"customer.address_postal_code": strings.Repeat("9", 20)})},
		},
		{
			name:      "new customer with an unsure city",
			extracted: func(r *extraction.Result) { r.Customer.City.Confidence = 60 },
			saves:     []reviewSave{chooseCustomer(types.ContractReviewChoiceNew, "")},
			want:      []string{"overview needs_review customer.address_city"},
		},
		{
			name: "contract terms missing",
			saves: []reviewSave{values(types.ContractReviewStepOverview, map[string]string{
				"contract_value": "", "billing.currency": "", "term.effective_date": "", "term.term_months": ""})},
			want: []string{
				"overview invalid contract_value", "overview invalid billing.currency",
				"overview invalid term.effective_date", "overview invalid term.term_months"},
		},
		{
			name:  "duration of 0",
			saves: []reviewSave{values(types.ContractReviewStepOverview, map[string]string{"term.term_months": "0"})},
			want:  []string{"overview invalid term.term_months"},
		},
		{
			name:  "duration over ten years",
			saves: []reviewSave{values(types.ContractReviewStepOverview, map[string]string{"term.term_months": "121", "contract_value": "1867333.33"})},
			want:  []string{"overview invalid term.term_months"},
		},
		{
			name:      "stated end date is the anniversary",
			extracted: func(r *extraction.Result) { r.Term.EndDate = read("2027-11-01", 95, 3, "ends November 1, 2027") },
			want:      []string{"overview needs_review term.term_months"},
		},
		{
			name:      "stated end date, duration confirmed",
			extracted: func(r *extraction.Result) { r.Term.EndDate = read("2027-11-01", 95, 3, "ends November 1, 2027") },
			saves:     []reviewSave{confirm(types.ContractReviewStepOverview, "term.term_months")},
		},
		{
			name: "stated end date and an unsure duration are one entry",
			extracted: func(r *extraction.Result) {
				r.Term.EndDate = read("2027-11-01", 95, 3, "ends November 1, 2027")
				r.Term.TermMonths.Confidence = 50
			},
			want: []string{"overview needs_review term.term_months"},
		},

		{
			name:      "no product chosen for a charge that might match one",
			extracted: func(r *extraction.Result) { r.Charges[2].Name.Value = "Platform Licence Fee" },
			saves:     []reviewSave{{types.ContractReviewStepProducts, dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{"charges[0]": existingPlatform}}}},
			want:      []string{"products invalid charges[2]"},
		},
		{
			name:  "no product chosen for a charge that matches none",
			saves: []reviewSave{{types.ContractReviewStepProducts, dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{"charges[0]": existingPlatform}}}},
		},
		{
			name: "chosen product archived",
			after: func(t *testing.T, ctx context.Context, f *ingestFixture) {
				require.NoError(t, f.products.store.Delete(ctx, "prod_platform"))
			},
			want: []string{"products invalid charges[0]"},
		},
		{
			name:  "new product named with symbols only",
			saves: []reviewSave{chooseProducts(existingPlatform, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "--"})},
			want:  []string{"products invalid charges[2].name"},
		},
		{
			name:  "new product whose key is in the catalog",
			saves: []reviewSave{chooseProducts(existingPlatform, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "API overage"})},
			want:  []string{"products invalid charges[2].name"},
		},
		{
			name:  "new product whose name is in the catalog",
			saves: []reviewSave{chooseProducts(existingPlatform, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "Platform License Fee"})},
			want:  []string{"products invalid charges[2].name"},
		},
		{
			name:  "same existing product twice",
			saves: []reviewSave{chooseProducts(existingPlatform, existingPlatform)},
			want:  []string{"products invalid charges[2]"},
		},
		{
			name: "same new product twice",
			saves: []reviewSave{chooseProducts(dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "Setup & Go"},
				dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "setup go"})},
			want: []string{"products invalid charges[2]"},
		},
		{
			name:  "price missing",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": ""})},
			want:  []string{"products invalid charges[0].amount"},
		},
		{
			name:  "price of 0 on a charge that is not waived",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": "0"})},
			want:  []string{"products invalid charges[0].amount"},
		},
		{
			name:  "price that rounds to 0",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[2].amount": "0.001"})},
			want:  []string{"products invalid charges[2].amount"},
		},
		{
			name:      "unsure waiver",
			extracted: func(r *extraction.Result) { r.Charges[1].Amount.Confidence, r.Charges[1].Name.Confidence = 60, 60 },
			want:      []string{"products needs_review charges[1].amount"},
		},
		{
			name:  "price period missing",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount_period": ""})},
			want:  []string{"products invalid charges[0].amount_period"},
		},
		{
			name:  "price period weekly",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount_period": "WEEKLY"})},
			want:  []string{"products invalid charges[0].amount_period"},
		},
		{
			name: "recurring charge priced for one time",
			extracted: func(r *extraction.Result) {
				r.Charges[0].ServiceStart.Confidence, r.Charges[0].DeliveryDate = 60, read("2026-12-15", 60, 9, "")
			},
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount_period": "ONETIME"})},
			want:  []string{"revenue needs_review charges[0].delivery_date"},
		},
		{
			name:  "products do not add up",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": "184000.01"})},
			want:  []string{"products invalid contract_value"},
		},
		{
			name:  "everything removed",
			saves: []reviewSave{{types.ContractReviewStepProducts, dto.SaveContractReviewRequest{RemovedCharges: []string{"charges[0]", "charges[2]"}}}},
			want:  []string{"products invalid charges"},
		},
		{
			name:  "frequency cleared",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"charges[0].billing_period": ""})},
			want:  []string{"invoicing invalid charges[0].billing_period"},
		},
		{
			name:  "frequency weekly",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"charges[0].billing_period": "WEEKLY"})},
			want:  []string{"invoicing invalid charges[0].billing_period"},
		},
		{
			name: "quarterly over 10 months",
			extracted: func(r *extraction.Result) {
				r.Term.TermMonths.Value, r.ContractValue.Value = "10", "165333.33"
				r.Charges[0].ServiceStart, r.Charges[0].ServiceEnd = missing(), missing()
			},
			want: []string{"invoicing invalid charges[0].billing_period"},
		},
		{
			name:      "frequency not stated",
			extracted: func(r *extraction.Result) { r.Charges[0].BillingPeriod = missing() },
			want:      []string{"invoicing needs_review charges[0].billing_period"},
		},
		{
			name:      "frequency not stated, price period confirmed",
			extracted: func(r *extraction.Result) { r.Charges[0].BillingPeriod = missing() },
			saves:     []reviewSave{confirm(types.ContractReviewStepInvoicing, "charges[0].billing_period")},
		},
		{
			name:      "frequency not stated, then chosen",
			extracted: func(r *extraction.Result) { r.Charges[0].BillingPeriod = missing() },
			saves:     []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"charges[0].billing_period": "MONTHLY"})},
		},
		{
			name:  "payment terms blank",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": ""})},
			want:  []string{"invoicing invalid billing.payment_terms"},
		},
		{
			name:  "payment terms of 366 days",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": "366 NET"})},
			want:  []string{"invoicing invalid billing.payment_terms"},
		},
		{
			name:  "payment terms due on receipt",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": "DUE_ON_RECEIPT"})},
		},
		{
			name:  "payment terms end of next month",
			saves: []reviewSave{values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": "END_OF_NEXT_MONTH"})},
		},

		{
			name:  "revenue amount changed",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.Value = "100000" })},
			want:  []string{"revenue invalid contract_value"},
		},
		{
			name: "price and contract value raised under a changed revenue amount",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.Value = "184000.01" }),
				values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": "200000"}), values(types.ContractReviewStepOverview, map[string]string{"contract_value": "212000"})},
			want: []string{"revenue invalid contract_value"},
		},
		{
			name: "price and contract value raised under an untouched revenue line",
			saves: []reviewSave{values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": "200000"}),
				values(types.ContractReviewStepOverview, map[string]string{"contract_value": "212000"})},
		},
		{
			name:  "revenue amount cleared",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.Value = "" })},
			want:  []string{"revenue invalid charges[0]"},
		},
		{
			name: "revenue adds up with 9 decimal places",
			saves: []reviewSave{{types.ContractReviewStepRevenue, dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{
				{Source: "charges[0]", Kind: types.ContractPromiseKindFixed, Value: "183999.999999999"},
				{Source: "charges[2]", Kind: types.ContractPromiseKindFixed, Value: "12000.000000001"}}}}},
			want: []string{"revenue invalid charges[0]", "revenue invalid charges[2]"},
		},
		{
			name: "revenue adds up with 8 decimal places",
			saves: []reviewSave{{types.ContractReviewStepRevenue, dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{
				{Source: "charges[0]", Kind: types.ContractPromiseKindFixed, Value: "183999.99999999"},
				{Source: "charges[2]", Kind: types.ContractPromiseKindFixed, Value: "12000.00000001"}}}}},
		},
		{
			name:  "service dates cleared",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceStart, p.ServiceEnd = "", "" })},
			want:  []string{"revenue invalid charges[0]"},
		},
		{
			name:  "duration of 0",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceDurationUnit = types.ContractServiceDurationMonth })},
			want:  []string{"revenue invalid charges[0]"},
		},
		{
			name:  "service ends the day before it starts",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceStart, p.ServiceEnd = "2026-12-02", "2026-12-01" })},
			want:  []string{"revenue invalid charges[0]"},
		},
		{
			name:  "service starts before the term",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceStart = "2026-10-31" })},
			want:  []string{"revenue invalid charges[0]"},
		},
		{
			name: "service ends after the term",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) {
				p.ServiceDuration, p.ServiceDurationUnit = 13, types.ContractServiceDurationMonth
			})},
			want: []string{"revenue invalid charges[0]"},
		},
		{
			name: "delivered after the term",
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) {
				p.Recognition, p.DeliveryDate = "point_in_time", "2027-11-01"
			})},
			want: []string{"revenue invalid charges[0]"},
		},
		{
			name:      "as invoiced needs no dates",
			extracted: func(r *extraction.Result) { r.Charges[0].ServiceStart.Confidence = 60 },
			saves: []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) {
				p.Recognition, p.ServiceStart, p.ServiceEnd = types.RecognitionMethodAsInvoiced, "", ""
			})},
		},
		{
			name:      "unsure service start",
			extracted: func(r *extraction.Result) { r.Charges[0].ServiceStart.Confidence = 60 },
			want:      []string{"revenue needs_review charges[0].service_start"},
		},
		{
			name:      "unsure service start, confirmed",
			extracted: func(r *extraction.Result) { r.Charges[0].ServiceStart.Confidence = 60 },
			saves:     []reviewSave{confirm(types.ContractReviewStepRevenue, "charges[0].service_start")},
		},
		{
			name:      "unsure service start, dates changed",
			extracted: func(r *extraction.Result) { r.Charges[0].ServiceStart.Confidence = 60 },
			saves:     []reviewSave{changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceStart = "2026-12-01" })},
		},
		{
			name: "unsure values a one-time fee doesn't use",
			extracted: func(r *extraction.Result) {
				r.Charges[2].ServiceStart, r.Charges[2].BillingPeriod = read("2026-12-01", 60, 9, ""), read("MONTHLY", 60, 9, "")
			},
		},
		{
			name: "something wrong on every stage",
			saves: []reviewSave{
				changeRevenue(func(p *dto.ContractReviewPromise) { p.Value = "1" }),
				values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": ""}),
				chooseProducts(existingPlatform, existingPlatform),
				values(types.ContractReviewStepOverview, map[string]string{"billing.currency": ""}),
			},
			want: []string{"overview invalid billing.currency", "products invalid charges[2]", "invoicing invalid billing.payment_terms", "revenue invalid contract_value"},
		},
		{
			name: "unsure values come in stage order, without the contract type and only for billed charges",
			extracted: func(r *extraction.Result) {
				r.Charges[0].BillingPeriod.Confidence = 60
				r.Charges[0].Name.Confidence = 60
				r.Charges[1].BillingPeriod.Confidence = 60
				r.ContractType.Confidence, r.Term.EffectiveDate.Confidence = 88, 88
				r.Term.NoticeDays.Confidence = 60
			},
			want: []string{"overview needs_review term.effective_date", "products needs_review charges[0].name", "invoicing needs_review charges[0].billing_period"},
		},
		{
			name: "unsure values confirmed or edited",
			extracted: func(r *extraction.Result) {
				r.Charges[0].Name.Confidence = 60
				r.Term.EffectiveDate.Confidence = 60
			},
			saves: []reviewSave{confirm(types.ContractReviewStepOverview, "term.effective_date"), values(types.ContractReviewStepProducts, map[string]string{"charges[0].name": "Platform"})},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			id := readyReview(ctx, t, f, tt.extracted)
			save(ctx, t, f, id, tt.saves...)
			if tt.after != nil {
				tt.after(t, ctx, f)
			}
			require.Equal(t, append([]string{}, tt.want...), validationsOf(ctx, t, f, id))
		})
	}
}

func TestReview_StartsOnTheSignedDate(t *testing.T) {
	const start = "term.effective_date"
	overview := types.ContractReviewStepOverview
	sign := func(date string) reviewSave { return values(overview, map[string]string{"term.signed_date": date}) }
	asks := []string{"overview needs_review " + start}
	tests := []struct {
		name   string
		signed string
		saves  []reviewSave
		want   []string
		start  string
		end    string
	}{
		{name: "asks to confirm it", signed: "2026-10-24", want: asks, start: "2026-10-24", end: "2027-10-23"},
		{name: "follows a corrected signed date", signed: "2026-10-24", saves: []reviewSave{sign("2026-10-27")}, want: asks, start: "2026-10-27", end: "2027-10-26"},
		{name: "follows a signed date the file didn't have", saves: []reviewSave{sign("2026-10-27")}, want: asks, start: "2026-10-27", end: "2027-10-26"},
		{name: "confirmed, then the signed date is corrected", signed: "2026-10-24", saves: []reviewSave{confirm(overview, start), sign("2026-10-27")}, start: "2026-10-24", end: "2027-10-23"},
		{name: "typed as the signed date, then that is corrected", signed: "2026-10-24",
			saves: []reviewSave{values(overview, map[string]string{start: "2026-10-24"}), sign("2026-10-27")}, start: "2026-10-24", end: "2027-10-23"},
		{name: "cleared, then the signed date is corrected", signed: "2026-10-24",
			saves: []reviewSave{values(overview, map[string]string{start: ""}), sign("2026-10-27")}, want: []string{"overview invalid " + start}},
		{name: "confirmed", signed: "2026-10-24", saves: []reviewSave{confirm(overview, start)}, start: "2026-10-24", end: "2027-10-23"},
		{name: "changed", signed: "2026-10-24", saves: []reviewSave{values(overview, map[string]string{start: "2026-12-01"})}, start: "2026-12-01", end: "2027-11-30"},
		{name: "cleared stays empty", signed: "2026-10-24", saves: []reviewSave{values(overview, map[string]string{start: ""})}, want: []string{"overview invalid " + start}},
		{name: "no signed date either", want: []string{"overview invalid " + start}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			id := readyReview(ctx, t, f, func(r *extraction.Result) {
				r.Term.EffectiveDate, r.Term.SignedDate.Value = missing(), tt.signed
				r.Charges[0].ServiceStart, r.Charges[0].ServiceEnd = missing(), missing()
			})
			var answer *dto.ContractReviewResponse
			for _, s := range tt.saves {
				var err error
				answer, err = f.svc.SaveReviewStep(ctx, id, s.step, &s.req)
				require.NoError(t, err)
			}
			require.Equal(t, append([]string{}, tt.want...), validationsOf(ctx, t, f, id))

			got, err := f.svc.GetReview(ctx, id)
			require.NoError(t, err)
			if answer != nil {
				require.Equal(t, got, answer, "the save answers with the same review")
			}
			require.Equal(t, tt.start, got.Result.Term.EffectiveDate.Value)
			require.Empty(t, got.Result.Term.EffectiveDate.Quote)
			require.Equal(t, tt.end, got.Result.Derived.EndDate.Value)
			require.Equal(t, tt.start, got.Revenue[0].FirstDay, "a product without its own dates starts with the contract")

			req := draftOf(ctx, t, f, id)
			if tt.start == "" {
				require.Nil(t, req.TermStart)
				return
			}
			require.Equal(t, tt.start, req.TermStart.Format(dateLayout), "creation starts on the same day")
		})
	}
}

func TestGetReviewValidations_NoCustomerChosen(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.extractor.out.Result.Customer.City.Confidence = 60
	id := extractedContract(t, ctx, f)

	got := validationsOf(ctx, t, f, id)
	require.Contains(t, got, "overview invalid customer_match")
	require.NotContains(t, got, "overview needs_review customer.address_city", "the details only matter for a new customer")
}

func TestGetReviewValidations_ClearMatchesNeedNoSave(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedCustomers(t, ctx, f.customers)
	seedProducts(t, ctx, f.products)
	f.matcher.result = &suggestion.CustomerSuggestion{
		Candidates: []*suggestion.CustomerCandidate{candidate("cust_nw", 95, customersuggestion.SignalEmailExact)},
	}
	id := extractedContract(t, ctx, f)
	require.Contains(t, validationsOf(ctx, t, f, id), "overview invalid customer_match", "still matching")
	require.NoError(t, f.svc.MatchCustomer(ctx, id))

	got := validationsOf(ctx, t, f, id)
	require.NotContains(t, got, "overview invalid customer_match")
	require.NotContains(t, got, "products invalid charges[0]", "exactly one product has its name")
	require.NotContains(t, got, "products invalid charges[2]", "no product is close, so it is a new one")
	req := draftOf(ctx, t, f, id)
	require.Equal(t, "cust_nw", req.CustomerID)
	require.Equal(t, "prod_platform", req.Charges[0].ProductID)
	require.Equal(t, []dto.CreateProductRequest{{Name: "Implementation Fee", LookupKey: "implementation_fee"}}, req.Products)

	stored, err := f.contracts.GetByID(ctx, id)
	require.NoError(t, err)
	require.Nil(t, stored.Review(), "reading the validations saves nothing")
}

func TestGetReviewValidations_CustomerPreselected(t *testing.T) {
	likely := []*suggestion.CustomerCandidate{candidate("cust_nw_eu", 75, customersuggestion.SignalNameVariant), candidate("cust_nw", 80, customersuggestion.SignalNameVariant)}
	tests := []struct {
		name       string
		candidates []*suggestion.CustomerCandidate
		want       *dto.ContractReviewCustomer
		wantCity   bool
	}{
		{"the likeliest of two uncertain ones", likely, &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_nw"}, false},
		{"a new one when none matches", nil, &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceNew}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			seedCustomers(t, ctx, f.customers)
			f.extractor.out.Result.Customer.City.Confidence = 60
			f.matcher.result = &suggestion.CustomerSuggestion{Candidates: tt.candidates}
			id := extractedContract(t, ctx, f)
			require.NoError(t, f.svc.MatchCustomer(ctx, id))

			review, err := f.svc.GetReview(ctx, id)
			require.NoError(t, err)
			require.Equal(t, tt.want, review.Customer)
			got := validationsOf(ctx, t, f, id)
			require.NotContains(t, got, "overview invalid customer_match")
			require.NotContains(t, got, "overview needs_review customer_match", "an uncertain customer doesn't block")
			require.Equal(t, tt.wantCity, lo.Contains(got, "overview needs_review customer.address_city"), "a new customer's details are checked")
		})
	}
}

func TestGetReviewValidations_ProductCreatedAfterTheUpload(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedProducts(t, ctx, f.products)
	id := extractedContract(t, ctx, f)
	require.NoError(t, f.products.store.Create(ctx, product.NewBuilder(nil).
		WithID("prod_impl").WithName("Implementation Fee").WithLookupKey("implementation_fee").WithStatus(types.StatusPublished).Build()))

	review, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceExisting, ProductID: "prod_impl"}, review.Products["charges[2]"])
	require.Equal(t, "prod_impl", draftOf(ctx, t, f, id).Charges[2].ProductID)
}

func TestGetReviewValidations_AmountsInMessages(t *testing.T) {
	tests := []struct {
		name     string
		currency string
		want     []string
	}{
		{"dollars", "USD", []string{"The products come to $206,000.50 over the term, not the contract value of $196,000.", "Revenue comes to $112,000, not the contract value of $196,000."}},
		{"no currency yet", "", []string{"The products come to 206,000.50 over the term, not the contract value of 196,000.", "Revenue comes to 112,000, not the contract value of 196,000."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newIngestFixture()
			id := readyReview(ctx, t, f, nil)
			save(ctx, t, f, id, changeRevenue(func(p *dto.ContractReviewPromise) { p.Value = "100000" }),
				values(types.ContractReviewStepProducts, map[string]string{"charges[0].amount": "194000.50"}),
				values(types.ContractReviewStepOverview, map[string]string{"billing.currency": tt.currency}))

			resp, err := f.svc.GetReviewValidations(ctx, id)
			require.NoError(t, err)
			got := []string{}
			for _, v := range resp.Validations {
				if v.Path == contractValuePath {
					got = append(got, v.Message)
				}
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestGetReviewValidations_Created(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := extractedContract(t, ctx, f)
	require.NotEmpty(t, validationsOf(ctx, t, f, id))

	require.NoError(t, f.contracts.CreateAssociation(ctx, domainContract.NewAssociationBuilder(nil).
		WithContractID(id).WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()))
	require.Empty(t, validationsOf(ctx, t, f, id))
}

func TestGetReviewValidations_Errors(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	_, err := f.svc.GetReviewValidations(ctx, "contract_missing")
	require.True(t, ierr.IsNotFound(err), "got %v", err)

	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)
	_, err = f.svc.GetReviewValidations(ctx, c.ID())
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
}

func TestBuildDraft_CustomerTermAndProducts(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := readyReview(ctx, t, f, nil)

	req := draftOf(ctx, t, f, id)
	require.Equal(t, "cust_nw", req.CustomerID)
	require.Nil(t, req.Customer)
	require.Equal(t, "usd", req.Currency)
	require.True(t, req.ContractValue.Equal(decimal.NewFromInt(196000)))
	require.True(t, req.TermStart.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, req.TermEnd.Equal(time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)))
	require.Equal(t, []dto.CreateProductRequest{{Name: "Implementation Fee", LookupKey: "implementation_fee"}}, req.Products)
	require.Len(t, req.Charges, 2, "the waived charge is left out")
	require.Equal(t, "prod_platform", req.Charges[0].ProductID)
	require.True(t, req.Charges[0].TotalAmount.Equal(decimal.NewFromInt(184000)))
	require.Equal(t, "implementation_fee", req.Charges[1].ProductLookupKey)
	require.True(t, req.Charges[1].TotalAmount.Equal(decimal.NewFromInt(12000)))

	newYork := &customer.Customer{ID: "cust_ny", Name: "Harbor", Timezone: "America/New_York", EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel: types.BaseModel{TenantID: types.GetTenantID(ctx), Status: types.StatusPublished}}
	require.NoError(t, f.customers.Create(ctx, newYork))
	save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceExisting, "cust_ny"),
		chooseProducts(existingPlatform, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew, Name: "導入 支援"}))
	req = draftOf(ctx, t, f, id)
	require.Equal(t, "America/New_York", req.Timezone)
	require.True(t, req.TermStart.Equal(time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)), "midnight in New York, before the clocks change that day")
	require.True(t, req.TermEnd.Equal(time.Date(2027, 11, 1, 4, 0, 0, 0, time.UTC)))
	require.Equal(t, []dto.CreateProductRequest{{Name: "導入 支援", LookupKey: "導入_支援"}}, req.Products)

	save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceNew, ""))
	req = draftOf(ctx, t, f, id)
	require.Empty(t, req.CustomerID)
	require.Equal(t, &dto.CreateCustomerRequest{ExternalID: "cust-" + id, Name: "Northwind Health, Inc.", Email: "ap@northwindhealth.org",
		AddressLine1: "1200 Harbor Boulevard", AddressCity: "Seattle", AddressState: "WA", AddressPostalCode: "98101", AddressCountry: "US",
		Timezone: types.DefaultTimezone}, req.Customer)
	require.True(t, req.TermStart.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
}

func TestBuildDraft_InvoicingAndRevenue(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	id := readyReview(ctx, t, f, func(r *extraction.Result) { r.Charges[0].BillingTiming.Value = "arrears" })
	newYork := &customer.Customer{ID: "cust_ny", Name: "Harbor", Timezone: "America/New_York", EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel: types.BaseModel{TenantID: types.GetTenantID(ctx), Status: types.StatusPublished}}
	require.NoError(t, f.customers.Create(ctx, newYork))
	save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceExisting, "cust_ny"),
		changeRevenue(func(p *dto.ContractReviewPromise) { p.ServiceStart, p.ServiceEnd = "2026-12-01", "2027-06-30" }))

	req := draftOf(ctx, t, f, id)
	require.Equal(t, types.PaymentTermsTypeDays, *req.PaymentTermsType)
	require.Equal(t, 30, *req.PaymentTermsDays)

	require.Equal(t, types.BILLING_PERIOD_QUARTER, req.Charges[0].BillingPeriod)
	require.Equal(t, types.InvoiceCadenceArrear, *req.Charges[0].BillingTerms[0].InvoiceCadence)
	items, err := chargeLineItems(req, 0, req.Charges[0], "prod_platform")
	require.NoError(t, err)
	require.Equal(t, "46000", items[0].Price.Amount.String(), "184,000 over four quarters")
	require.Equal(t, types.BillingTermKindOnce, req.Charges[1].BillingTerms[0].Kind)
	require.Equal(t, "12000", req.Charges[1].BillingTerms[0].Value.String())

	location := types.LoadTimezone("America/New_York")
	require.Len(t, req.PerformanceObligations, 2)
	platform, setup := req.PerformanceObligations[0], req.PerformanceObligations[1]
	require.Equal(t, "Platform Fee", platform.Name)
	require.Equal(t, "prod_platform", platform.ProductID)
	require.Equal(t, types.RecognitionMethodStraightLine, platform.RecognitionMethod)
	require.True(t, platform.ServiceStart.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, location)))
	require.True(t, platform.ServiceEnd.Equal(time.Date(2027, 7, 1, 0, 0, 0, 0, location)), "the day after the last day of service")
	require.Equal(t, "184000", platform.AllocatedAmount.String())
	require.Equal(t, "Implementation services", setup.Name)
	require.Equal(t, "implementation_fee", setup.ProductLookupKey)
	require.Equal(t, types.RecognitionMethodPointInTime, setup.RecognitionMethod)
	require.True(t, setup.ServiceStart.Equal(time.Date(2026, 12, 15, 0, 0, 0, 0, location)))
	require.True(t, setup.ServiceEnd.Equal(setup.ServiceStart))

	save(ctx, t, f, id, values(types.ContractReviewStepInvoicing, map[string]string{"billing.payment_terms": "DUE_ON_RECEIPT"}))
	req = draftOf(ctx, t, f, id)
	require.Equal(t, types.PaymentTermsTypeDueOnReceipt, *req.PaymentTermsType)
	require.Nil(t, req.PaymentTermsDays)
}

// Creation accepts every review with nothing left to do.
func TestBuildDraft_CompleteDraftAcceptsAnEmptyList(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func(options ...string) string { return options[rng.Intn(len(options))] }
	// often gives the usual value four times in five.
	often := func(usual string, others ...string) string {
		if rng.Intn(5) > 0 {
			return usual
		}
		return pick(others...)
	}

	accepted := 0
	for n := 0; n < 300; n++ {
		ctx := testutil.SetupContext()
		f := newIngestFixture()
		seedProducts(t, ctx, f.products)
		timezone := pick("", "UTC", "America/New_York", "Asia/Kolkata", "America/Santiago", "Asia/Beirut", "Pacific/Auckland")
		require.NoError(t, f.customers.Create(ctx, &customer.Customer{ID: "cust_1", Name: "Harbor", Timezone: timezone, EnvironmentID: types.GetEnvironmentID(ctx),
			BaseModel: types.BaseModel{TenantID: types.GetTenantID(ctx), Status: types.StatusPublished}}))

		r := f.extractor.out.Result
		r.Billing.Currency.Value = pick("USD", "JPY", "KWD", "INR")
		r.Billing.PaymentTerms.Value = often("30 NET", "", "DUE_ON_RECEIPT", "END_OF_MONTH", "366 NET")
		r.Term.EffectiveDate.Value = time.Date(2024, 1, 1+rng.Intn(1400), 0, 0, 0, 0, time.UTC).Format(dateLayout)
		r.Term.TermMonths.Value = pick("0", "1", "3", "6", "10", "12", "18", "24", "36", "120", "121")
		months, _ := f.svc.parseInt(r.Term.TermMonths.Value)
		r.Charges = nil
		products := map[string]dto.ContractReviewProduct{}
		total := decimal.Zero
		for i := range 1 + rng.Intn(4) {
			ch := f.svc.blankCharge(types.ContractChargeKind(pick("recurring_fixed", "recurring_fixed", "one_time")))
			ch.Added = false
			ch.Name.Value = fmt.Sprintf("Product %d", i)
			ch.Amount.Value = often(fmt.Sprintf("%d.%02d", 1+rng.Intn(90000), rng.Intn(100)), "", "0", "0.001")
			ch.Waived = ch.Amount.Value == "0" && rng.Intn(2) == 0
			ch.AmountPeriod.Value = often(pick("MONTHLY", "QUARTERLY", "HALF_YEARLY", "ANNUAL"), "", "WEEKLY", "ONETIME")
			ch.BillingPeriod.Value = often(pick("MONTHLY", "QUARTERLY", "HALF_YEARLY", "ANNUAL"), "", "DAILY")
			ch.BillingTiming.Value = pick("advance", "arrears")
			if rng.Intn(5) == 0 {
				ch.ServiceStart.Value, ch.ServiceMonths.Value = r.Term.EffectiveDate.Value, pick("1", "6", "12")
				ch.DeliveryDate.Value = pick(r.Term.EffectiveDate.Value, "2025-06-15")
			}
			r.Charges = append(r.Charges, ch)
			products[fmt.Sprintf("charges[%d]", i)] = dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew}
			value, _ := decimal.NewFromString(f.svc.chargeValue(ch, months, r.Billing.Currency.Value))
			total = total.Add(value)
		}
		if rng.Intn(2) == 0 {
			products["charges[0]"] = existingPlatform
		}
		r.ContractValue.Value = often(total.String(), "1000")

		id := extractedContract(t, ctx, f)
		save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceExisting, "cust_1"), reviewSave{types.ContractReviewStepProducts, dto.SaveContractReviewRequest{Products: products}})
		if rng.Intn(2) == 0 {
			save(ctx, t, f, id, chooseCustomer(types.ContractReviewChoiceNew, ""))
		}
		if rng.Intn(2) == 0 {
			save(ctx, t, f, id, confirm(types.ContractReviewStepInvoicing, "charges[0].billing_period"))
		}
		if rng.Intn(4) == 0 {
			line := dto.ContractReviewPromise{Source: "charges[0]", Recognition: "straight_line", ServiceStart: r.Term.EffectiveDate.Value, ServiceEnd: pick("2025-06-15", "2027-01-31", "")}
			if rng.Intn(2) == 0 {
				line.Recognition, line.DeliveryDate = "point_in_time", r.Term.EffectiveDate.Value
			}
			save(ctx, t, f, id, reviewSave{types.ContractReviewStepRevenue, dto.SaveContractReviewRequest{Promises: []dto.ContractReviewPromise{line}}})
		}

		if len(validationsOf(ctx, t, f, id)) > 0 {
			continue
		}
		accepted++
		creation := newCompleteFixture(t, ctx, draftContract())
		creation.catalog.timezone = lo.CoalesceOrEmpty(timezone, types.DefaultTimezone)
		_, err := creation.svc.CompleteDraft(ctx, "contract_1", draftOf(ctx, t, f, id))
		require.NoError(t, err, "review %d: %s, %+v", n, r.Term.TermMonths.Value, r.Charges)
	}
	require.Greater(t, accepted, 30, "enough reviews reach creation")
	t.Logf("creation accepted %d of 300 reviews", accepted)
}

func TestBuildDraft_TotalsRoundToTheCurrency(t *testing.T) {
	tests := []struct {
		name, amount   string
		currency, want string
	}{
		{"two decimals", "100", "USD", "333.33"},
		{"yen has none", "1000", "JPY", "3333"},
		{"dinar has three", "100", "KWD", "333.333"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := extraction.Charge{Kind: types.ContractChargeKindRecurringFixed, Amount: extraction.Term{Value: tt.amount}, AmountPeriod: extraction.Term{Value: "QUARTERLY"}}
			require.Equal(t, tt.want, enricher().chargeValue(ch, 10, tt.currency))
		})
	}
}

// creatableReview is a readyReview on existing products, with the services that creation needs.
func creatableReview(ctx context.Context, t *testing.T) (*ingestFixture, *fakeSubscriptions, *testutil.InMemoryPOBStore, string) {
	t.Helper()
	f := newIngestFixture()
	subs, pobs := &fakeSubscriptions{}, testutil.NewInMemoryPOBStore(f.contracts)
	f.svc.db, f.svc.subscriptions, f.svc.plans = testutil.NewMockPostgresClient(nil), subs, &fakePlans{}
	f.svc.pobs = pobsvc.NewPerformanceObligationService(pobs, f.contracts, nil, nil, nil, nil, nil, nil, nil)
	id := readyReview(ctx, t, f, nil)
	save(ctx, t, f, id, chooseProducts(existingPlatform, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceExisting, ProductID: "prod_api_overage"}))
	return f, subs, pobs, id
}

func TestCompleteDraft_FromTheReview(t *testing.T) {
	ctx := testutil.SetupContext()
	f, subs, pobs, id := creatableReview(ctx, t)
	want := draftOf(ctx, t, f, id)

	resp, err := f.svc.CompleteDraft(ctx, id, nil)
	require.NoError(t, err)
	require.Equal(t, "cust_nw", resp.CustomerID)
	require.Equal(t, "196000", resp.ContractValue.String())
	require.Len(t, subs.created, 1)
	require.Len(t, subs.activated, 1)
	require.True(t, subs.created[0].StartDate.Equal(*want.TermStart))
	require.Len(t, subs.created[0].LineItems, 2)

	created, err := pobs.List(ctx, &pobRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), ContractIDs: []string{id}})
	require.NoError(t, err)
	allocated := decimal.Zero
	for _, p := range created {
		allocated = allocated.Add(p.AllocatedAmount())
	}
	require.Equal(t, "196000", allocated.String())

	_, err = f.svc.CompleteDraft(ctx, id, nil)
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
	require.Len(t, subs.created, 1, "a second call creates nothing")
}

func TestCompleteDraft_RefusesTheReviewWhileValidationsAreLeft(t *testing.T) {
	ctx := testutil.SetupContext()
	f, subs, _, id := creatableReview(ctx, t)
	archived, err := f.customers.Get(ctx, "cust_nw")
	require.NoError(t, err)
	archived.Status = types.StatusArchived
	require.NoError(t, f.customers.Update(ctx, archived))
	left, err := f.svc.GetReviewValidations(ctx, id)
	require.NoError(t, err)
	require.Len(t, left.Validations, 1)

	_, refused := f.svc.CompleteDraft(ctx, id, nil)
	require.True(t, ierr.IsValidation(refused), "got %v", refused)
	want, err := json.Marshal(left.Validations)
	require.NoError(t, err)
	got, err := json.Marshal(ierr.ReportableDetails(refused)["validations"])
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))
	require.Empty(t, subs.created)
}
