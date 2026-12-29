package contract_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// noProducts is an empty catalog, so every product of a contract is new.
type noProducts struct{ interfaces.ProductService }

func (noProducts) GetProducts(context.Context, *productRepo.Filter) (*dto.ListProductsResponse, error) {
	return &dto.ListProductsResponse{}, nil
}

// TestGetReviewSchedules reads the schedules of an uploaded contract that starts on 2026-06-12 for 12 months unless
// the case changes it. Invoices read date:total, months period:invoiced/recognized/arr.
func TestGetReviewSchedules(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_schedules")
	term := func(value string) extraction.Term { return extraction.Term{Value: value, Confidence: 95} }
	yearly := func(name, amount, billed, timing string) extraction.Charge {
		return extraction.Charge{Kind: types.ContractChargeKindRecurringFixed, Name: term(name), Amount: term(amount), AmountPeriod: term("ANNUAL"),
			BillingPeriod: term(billed), BillingTiming: term(timing)}
	}
	caribou := []extraction.Charge{yearly("Platform", "60000", "MONTHLY", "advance"), yearly("Usage", "100000", "MONTHLY", "advance"), yearly("Support", "24000", "MONTHLY", "advance")}

	tests := []struct {
		name         string
		charges      []extraction.Charge
		change       func(r *extraction.Result)
		timezone     string
		asInvoiced   string                   // the charge the reviewer set to as invoiced
		amortization types.AmortizationMethod // of the POBs the contract already has
		invoices     []string                 // the first and last when there are more than five
		months       []string                 // likewise
		counts       [2]int
		totals       string // invoiced/recognized
		sources      string // of the first month's invoiced and recognized amounts, when given
	}{
		{
			// TODO(FLE-3153): 184000 once each invoice bills back the cents rounding dropped.
			name: "three monthly products in advance", charges: caribou,
			invoices: []string{"2026-06-12:15333.33", "2027-05-12:15333.33"},
			months:   []string{"2026-06:15333.33/9711.12/184000", "2027-06:0/5622.22/184000"},
			counts:   [2]int{12, 13}, totals: "183999.96/184000",
		},
		{
			name: "a created contract keeps its POBs' amortization", charges: caribou, amortization: types.AmortizationDaily,
			invoices: []string{"2026-06-12:15333.33", "2027-05-12:15333.33"},
			months:   []string{"2026-06:15333.33/9578.09/184000", "2027-06:0/5545.21/184000"},
			counts:   [2]int{12, 13}, totals: "183999.96/184000",
		},
		{
			name:     "in arrears the last invoice comes after the term",
			charges:  []extraction.Charge{yearly("Platform", "12000", "QUARTERLY", "arrears")},
			change:   func(r *extraction.Result) { r.Term.EffectiveDate = term("2026-06-01") },
			invoices: []string{"2026-09-01:3000", "2026-12-01:3000", "2027-03-01:3000", "2027-06-01:3000"},
			months:   []string{"2026-06:0/1000/12000", "2027-06:3000/0/0"},
			counts:   [2]int{4, 13}, totals: "12000/12000",
		},
		{
			name:     "as invoiced, each invoice is its month's revenue, the one after the term too",
			charges:  []extraction.Charge{yearly("Platform", "12000", "QUARTERLY", "arrears"), yearly("Support", "1200", "MONTHLY", "advance")},
			change:   func(r *extraction.Result) { r.Term.EffectiveDate, r.Term.TermMonths = term("2026-06-01"), term("3") },
			invoices: []string{"2026-06-01:100", "2026-07-01:100", "2026-08-01:100", "2026-09-01:3000"}, asInvoiced: "charges[0]",
			months: []string{"2026-06:100/100/13200", "2026-07:100/100/13200", "2026-08:100/100/13200", "2026-09:3000/3000/0"},
			counts: [2]int{4, 4}, totals: "3300/3300",
		},
		{
			name: "quarterly beside monthly and a one-time product on delivery",
			charges: []extraction.Charge{yearly("Platform", "12000", "QUARTERLY", "advance"), yearly("Support", "1200", "MONTHLY", "advance"),
				{Kind: types.ContractChargeKindOneTime, Name: term("Setup"), Amount: term("500"), AmountPeriod: term("ONETIME"), DeliveryDate: term("2026-06-30")}},
			change:   func(r *extraction.Result) { r.Term.TermMonths = term("3") },
			invoices: []string{"2026-06-12:3600", "2026-07-12:100", "2026-08-12:100"},
			months:   []string{"2026-06:3600/1196.66/13200", "2026-07:100/1100/13200", "2026-08:100/1100/13200", "2026-09:0/403.34/13200"},
			counts:   [2]int{3, 4}, totals: "3800/3800",
		},
		{
			name: "days are the customer's", timezone: "America/New_York",
			charges:  []extraction.Charge{yearly("Platform", "12000", "MONTHLY", "advance")},
			change:   func(r *extraction.Result) { r.Term.EffectiveDate, r.Term.TermMonths = term("2026-11-01"), term("2") },
			invoices: []string{"2026-11-01:1000", "2026-12-01:1000"},
			months:   []string{"2026-11:1000/1000/12000", "2026-12:1000/1000/12000"},
			counts:   [2]int{2, 2}, totals: "2000/2000",
		},
		{
			name:     "a currency without cents",
			charges:  []extraction.Charge{yearly("Platform", "12000", "MONTHLY", "advance")},
			change:   func(r *extraction.Result) { r.Billing.Currency, r.Term.TermMonths = term("JPY"), term("1") },
			invoices: []string{"2026-06-12:1000"},
			months:   []string{"2026-06:1000/641/12000", "2026-07:0/359/12000"},
			counts:   [2]int{1, 2}, totals: "1000/1000",
		},
		{
			name:    "an invoice that rounds to 0 is not listed",
			charges: []extraction.Charge{yearly("Platform", "5", "MONTHLY", "advance")},
			change:  func(r *extraction.Result) { r.Billing.Currency, r.Term.EffectiveDate = term("JPY"), term("2026-06-01") },
			months:  []string{"2026-06:0/0/5", "2027-05:0/0/5"},
			counts:  [2]int{0, 12}, totals: "0/5",
		},
		{
			name: "a waived product is in no list, and the next keeps its own path",
			charges: []extraction.Charge{
				{Kind: types.ContractChargeKindRecurringFixed, Name: term("Support"), Amount: term("0"), Waived: true, AmountPeriod: term("ANNUAL"), BillingPeriod: term("MONTHLY")},
				yearly("Platform", "12000", "MONTHLY", "advance")},
			sources:  "charges[1]",
			change:   func(r *extraction.Result) { r.Term.EffectiveDate, r.Term.TermMonths = term("2026-06-01"), term("1") },
			invoices: []string{"2026-06-01:1000"},
			months:   []string{"2026-06:1000/1000/12000"},
			counts:   [2]int{1, 1}, totals: "1000/1000",
		},
		{
			name: "a product with revenue dates outside the term is invoiced and not recognized",
			charges: []extraction.Charge{yearly("Platform", "12000", "MONTHLY", "advance"),
				{Kind: types.ContractChargeKindOneTime, Name: term("Setup"), Amount: term("500"), AmountPeriod: term("ONETIME"), DeliveryDate: term("2027-01-01")}},
			change:   func(r *extraction.Result) { r.Term.EffectiveDate, r.Term.TermMonths = term("2026-06-01"), term("1") },
			invoices: []string{"2026-06-01:1500"},
			months:   []string{"2026-06:1500/1000/12000"},
			counts:   [2]int{1, 1}, totals: "1500/1000",
		},
		{name: "no term", charges: caribou, change: func(r *extraction.Result) { r.Term.TermMonths = term("") }, totals: "0/0"},
		{name: "no start", charges: caribou, change: func(r *extraction.Result) { r.Term.EffectiveDate = term("") }, totals: "0/0"},
		{name: "no currency", charges: caribou, change: func(r *extraction.Result) { r.Billing.Currency = term("") }, totals: "0/0"},
		{name: "no price", charges: []extraction.Charge{yearly("Platform", "", "MONTHLY", "advance")}, totals: "0/0"},
		{name: "a price without its period", charges: []extraction.Charge{yearly("Platform", "1200", "MONTHLY", "advance")},
			change: func(r *extraction.Result) { r.Charges[0].AmountPeriod = term("") }, totals: "0/0"},
		{name: "a frequency longer than the term", charges: []extraction.Charge{yearly("Platform", "12000", "ANNUAL", "advance")},
			change: func(r *extraction.Result) { r.Term.TermMonths = term("6") }, totals: "0/0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &extraction.Result{Charges: tt.charges, Billing: extraction.Billing{Currency: term("USD"), PaymentTerms: term("30 NET")},
				Term: extraction.ContractTerm{EffectiveDate: term("2026-06-12"), TermMonths: term("12")}}
			if tt.change != nil {
				tt.change(r)
			}
			raw, err := json.Marshal(extraction.Extraction{Result: r})
			require.NoError(t, err)

			contracts, customers := testutil.NewInMemoryContractStore(), testutil.NewInMemoryCustomerStore()
			c := domainContract.NewBuilder(nil).WithID("contract_1").WithDocument(&types.ContractDocument{Key: "c.pdf"}).WithContractStatus(types.ContractStatusDraft).
				WithExtractionStatus(types.ContractExtractionStatusCompleted).WithExtraction(raw).WithStatus(types.StatusPublished).Build()
			require.NoError(t, contracts.Create(ctx, c))
			pobStore := testutil.NewInMemoryPOBStore(contracts)
			if tt.amortization != "" {
				require.NoError(t, pobStore.Create(ctx, domainPOB.NewBuilder(nil).WithID("pob_1").WithContractID(c.ID()).
					WithAmortizationMethod(tt.amortization).WithStatus(types.StatusPublished).Build()))
			}
			pobs := pobsvc.NewPerformanceObligationService(pobStore, contracts, nil, nil, nil, nil, nil, nil, journalsvc.NewJournalService(testutil.NewInMemoryJournalStore(testutil.NewInMemoryAccountingPeriodStore()), nil))
			ingest := contractsvc.NewContractIngestService(contracts, nil, nil, contractsvc.NewContractService(contracts), pobs, nil, nil, nil, nil,
				testutil.NewStoreCustomerService(customers), noProducts{}, nil, nil, logger.NewNoopLogger())
			if tt.timezone != "" {
				require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", Name: "Harbor", Timezone: tt.timezone, EnvironmentID: "env_schedules", BaseModel: types.GetDefaultBaseModel(ctx)}))
				_, err := ingest.SaveReviewStep(ctx, c.ID(), types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{
					Customer: &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: "cust_1"}})
				require.NoError(t, err)
			}

			if tt.asInvoiced != "" {
				_, err := ingest.SaveReviewStep(ctx, c.ID(), types.ContractReviewStepRevenue, &dto.SaveContractReviewRequest{
					Promises: []dto.ContractReviewPromise{{Source: tt.asInvoiced, Recognition: types.RecognitionMethodAsInvoiced}}})
				require.NoError(t, err)
			}

			got, err := ingest.GetReviewSchedules(ctx, c.ID())
			require.NoError(t, err)
			require.NotNil(t, got.Invoices, "an empty list, never null")
			require.NotNil(t, got.Months, "an empty list, never null")

			var invoices, months []string
			for _, inv := range got.Invoices {
				total := decimal.Zero
				for _, line := range inv.Lines {
					require.NotEmpty(t, line.Source)
					require.LessOrEqual(t, line.PeriodStart, line.PeriodEnd)
					total = total.Add(line.Amount)
				}
				require.True(t, total.Equal(inv.Total), "lines add up to the invoice")
				invoices = append(invoices, inv.Date+":"+inv.Total.String())
			}
			for _, m := range got.Months {
				invoiced, recognized := decimal.Zero, decimal.Zero
				for _, amount := range m.InvoicedBySource {
					invoiced = invoiced.Add(amount)
				}
				for _, amount := range m.RecognizedBySource {
					recognized = recognized.Add(amount)
				}
				require.True(t, invoiced.Equal(m.Invoiced) && recognized.Equal(m.Recognized), "products add up to the month")
				months = append(months, fmt.Sprintf("%s:%s/%s/%s", m.Period, m.Invoiced, m.Recognized, m.ARR))
			}
			require.Equal(t, tt.counts, [2]int{len(invoices), len(months)}, "%v %v", invoices, months)
			ends := func(rows []string) []string {
				if len(rows) > 5 {
					return []string{rows[0], rows[len(rows)-1]}
				}
				return rows
			}
			require.Equal(t, tt.invoices, ends(invoices))
			require.Equal(t, tt.months, ends(months))
			if tt.sources != "" {
				require.Contains(t, got.Months[0].InvoicedBySource, tt.sources)
				require.Contains(t, got.Months[0].RecognizedBySource, tt.sources)
			}
			require.Equal(t, tt.totals, got.InvoicedTotal.String()+"/"+got.RecognizedTotal.String())
		})
	}
}
