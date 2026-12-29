package revrec

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

// billingStub gives its documents for any scope.
type billingStub struct {
	billingsvc.BillingAccountingService
	documents []domainAccounting.Document
}

func (b billingStub) RevenueDocuments(context.Context, domainJournal.Scope) ([]domainAccounting.Invoice, []domainAccounting.CreditNote, error) {
	var invoices []domainAccounting.Invoice
	var creditNotes []domainAccounting.CreditNote
	for _, document := range b.documents {
		switch d := document.(type) {
		case domainAccounting.Invoice:
			invoices = append(invoices, d)
		case domainAccounting.CreditNote:
			creditNotes = append(creditNotes, d)
		}
	}
	return invoices, creditNotes, nil
}

func TestUsageEarned(t *testing.T) {
	d := decimal.RequireFromString
	at := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }
	usage := domainPOB.NewBuilder(nil).WithID("pob_usage").WithRecognitionMethod(types.RecognitionMethodAsConsumed).Build()

	line := func(pobID, amount string, start, end time.Time) domainAccounting.Line {
		return domainAccounting.Line{POBID: pobID, Amount: d(amount), PeriodStart: start, PeriodEnd: end}
	}
	april := domainAccounting.Invoice{ID: "inv_apr", Timezone: time.UTC, EarnedOverTimeLines: []domainAccounting.Line{
		line("pob_usage", "90", at(4, 1), at(5, 1)),
		line("pob_seats", "999", at(4, 1), at(5, 1)),
	}}
	upgrade := domainAccounting.Invoice{ID: "inv_upgrade", Timezone: time.UTC, EarnedOverTimeLines: []domainAccounting.Line{
		line("pob_usage", "-30", at(4, 21), at(5, 1)),
		line("pob_usage", "40", at(4, 21), at(5, 1)),
	}}
	noPeriod := domainAccounting.Invoice{ID: "inv_no_period", Timezone: time.UTC, EarnedOverTimeLines: []domainAccounting.Line{line("pob_usage", "50", at(4, 1), at(4, 1))}}
	voided := domainAccounting.Invoice{ID: "inv_void", Timezone: time.UTC, VoidedOn: at(4, 10), EarnedOverTimeLines: []domainAccounting.Line{line("pob_usage", "1000", at(4, 1), at(5, 1))}}

	tests := []struct {
		name     string
		invoices []domainAccounting.Invoice
		asOf     time.Time
		want     string
	}{
		{"invoice lines and proration lines add, each over its own period", []domainAccounting.Invoice{april, upgrade}, at(5, 1), "100"},
		{"a line earns on the days it covers", []domainAccounting.Invoice{april}, at(4, 16), "45"},
		{"a line without a period earns when the invoice was finalized", []domainAccounting.Invoice{noPeriod}, at(4, 2), "50"},
		{"a voided invoice earns nothing", []domainAccounting.Invoice{april, voided}, at(5, 1), "90"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usageEarned([]*domainPOB.PerformanceObligation{usage}, tt.invoices, tt.asOf)

			require.Len(t, got, 1, "a fixed POB's line is left out")
			require.True(t, d(tt.want).Equal(got["pob_usage"].Round(2)), "want %s, got %s", tt.want, got["pob_usage"])
		})
	}
}

// TestEarnedToDate earns a straight-line POB from its allocation and an as-consumed POB from its invoices.
func TestEarnedToDate(t *testing.T) {
	ctx := testutil.SetupContext()
	d := decimal.NewFromInt
	at := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }

	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_1", Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx)}))

	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()))
	// Seats earn their 90 allocated over April straight line, usage what it bills.
	pob := func(id string, method types.RecognitionMethod, allocated int64) *domainPOB.PerformanceObligation {
		return domainPOB.NewBuilder(nil).WithID(id).WithContractID(c.ID()).WithProductID("prod_" + id).WithName(id).
			WithRecognitionMethod(method).WithAllocatedAmount(d(allocated)).WithServiceStart(at(4, 1)).WithServiceEnd(lo.ToPtr(at(5, 1))).
			WithAmortizationMethod(types.AmortizationPeriodEvenProrated).WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()
	}
	require.NoError(t, pobs.Create(ctx, pob("pob_seats", types.RecognitionMethodStraightLine, 90)))
	require.NoError(t, pobs.Create(ctx, pob("pob_usage", types.RecognitionMethodAsConsumed, 0)))

	line := func(pobID string, amount int64) domainAccounting.Line {
		return domainAccounting.Line{POBID: pobID, Amount: d(amount), PeriodStart: at(4, 1), PeriodEnd: at(5, 1)}
	}
	// A 100 credit note on usage on Apr 20, more than it earned, then its void on Apr 25; another of 10 on Jun 1.
	billing := billingStub{documents: []domainAccounting.Document{
		domainAccounting.Invoice{ID: "inv_apr", ContractID: c.ID(), Timezone: time.UTC, FinalizedOn: at(4, 1), EarnedOverTimeLines: []domainAccounting.Line{line("pob_seats", 90), line("pob_usage", 50)}},
		domainAccounting.Invoice{ID: "inv_void", ContractID: c.ID(), Timezone: time.UTC, FinalizedOn: at(4, 1), VoidedOn: at(4, 2), EarnedOverTimeLines: []domainAccounting.Line{line("pob_seats", 1000)}},
		domainAccounting.CreditNote{ID: "cn_1", ContractID: c.ID(), FinalizedOn: at(4, 20), VoidedOn: at(4, 25), EarnedOverTimeLines: []domainAccounting.Line{{POBID: "pob_usage", Amount: d(100)}}},
		domainAccounting.CreditNote{ID: "cn_2", ContractID: c.ID(), FinalizedOn: at(6, 1), EarnedOverTimeLines: []domainAccounting.Line{{POBID: "pob_usage", Amount: d(10)}}},
	}}
	recognizer := &contractRecognizer{
		contractRepo: contracts,
		pobService:   pobsvc.NewPerformanceObligationService(pobs, contracts, nil, nil, nil),
		timezones:    timezones{subRepo: subs},
		billing:      billing,
	}

	// Apr 20 is today: the open month's preview ends there but counts the credit note posted that day.
	byDate, err := recognizer.earnedToDate(ctx, dto.EarnedToDateRequest{
		ContractID: c.ID(),
		AsOfs:      []time.Time{at(4, 16), at(4, 22), at(5, 3), at(4, 20)},
		Today:      at(4, 20),
	})
	require.NoError(t, err)
	require.Len(t, byDate, 4, "one map per asOf")
	midApril, credited, earned, creditedToday := byDate[0], byDate[1], byDate[2], byDate[3]

	require.Len(t, earned, 2, "every POB of the contract is present")
	require.Equal(t, "90", earned["pob_seats"].String(), "seats earn their allocation over April, whatever is billed")
	require.Equal(t, "50", earned["pob_usage"].String(), "usage: April's invoiced 50 only; the voided credit note nets out")
	require.Equal(t, "45", midApril["pob_seats"].String(), "15 of April's 30 days of the allocation")
	require.Equal(t, "25", midApril["pob_usage"].String(), "usage earns daily: 15 of April's 30 days")
	require.Equal(t, "0", credited["pob_usage"].String(), "the credit note takes the 35 earned by Apr 22 to zero until its void")
	require.Equal(t, "0", creditedToday["pob_usage"].String(), "a credit note posted today takes today's preview to zero at once")

	// On Jun 1 the asOf ends May, not a preview: a credit note posted that day belongs to June.
	firstOfMonth, err := recognizer.earnedToDate(ctx, dto.EarnedToDateRequest{ContractID: c.ID(), AsOfs: []time.Time{at(6, 1)}, Today: at(6, 1)})
	require.NoError(t, err)
	require.Equal(t, "50", firstOfMonth[0]["pob_usage"].String(), "a credit note on the 1st does not reduce the month before")
}
