package accounting

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type billingStub []domainAccounting.Invoice

// Load gives the events' invoices; the invoice named "inv_no_obligation" is one billing cannot load.
func (b billingStub) Load(_ context.Context, events []domainAccounting.Event) (map[string]domainAccounting.Document, map[string]error, error) {
	documents := map[string]domainAccounting.Document{}
	failed := map[string]error{}
	for _, event := range events {
		if event.SourceID == "inv_no_obligation" {
			failed[event.SourceID] = assert.AnError
		}
		for _, inv := range b {
			if inv.ID == event.SourceID {
				documents[inv.ID] = inv
			}
		}
	}
	return documents, failed, nil
}

type countedBilling struct {
	billingStub
	loads int
}

func (b *countedBilling) Load(ctx context.Context, events []domainAccounting.Event) (map[string]domainAccounting.Document, map[string]error, error) {
	b.loads++
	return b.billingStub.Load(ctx, events)
}

// countedJournal counts the posts, and fails them all when writeErr is set.
type countedJournal struct {
	journalsvc.JournalService
	posts    int
	writeErr error
}

func (j *countedJournal) Post(ctx context.Context, filter *journalRepo.Filter, entries []*domainJournal.Entry) error {
	j.posts++
	if j.writeErr != nil {
		return j.writeErr
	}
	return j.JournalService.Post(ctx, filter, entries)
}

func (b billingStub) EventsSince(context.Context, time.Time, domainJournal.Scope) ([]domainAccounting.Event, error) {
	var changed []domainAccounting.Event
	for _, inv := range b {
		changed = append(changed, domainAccounting.Event{Type: types.JournalEventInvoiceFinalized, SourceID: inv.ID})
	}
	return changed, nil
}

func (b billingStub) RevenueDocuments(context.Context, domainJournal.Scope) ([]domainAccounting.Invoice, []domainAccounting.CreditNote, error) {
	return nil, nil, nil
}

func (b billingStub) StandaloneInvoices(context.Context, ...*types.InvoiceFilter) ([]*invoice.Invoice, error) {
	return nil, nil
}

type revenueStub struct {
	revrecsvc.RevenueRecognitionService
	runs []revrecsvc.RecognitionRunRequest
}

func (r *revenueStub) RunRecognition(_ context.Context, req revrecsvc.RecognitionRunRequest) error {
	r.runs = append(r.runs, req)
	return nil
}

func TestHandleEvents(t *testing.T) {
	ctx := testutil.SetupContext()
	d := decimal.NewFromInt
	day := func(n int) time.Time { return time.Date(2026, time.January, n, 0, 0, 0, 0, time.UTC) }

	seats := func(amount int64, account types.LedgerAccountKey) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).WithAccount(account).WithNet(d(amount)).WithPOBID("pob_seats").Build()
	}

	periods := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periods)
	journal := journalsvc.NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periods))

	// The journal already holds 300 of revenue earned on the seats POB: 200 out of deferred, 100 not yet billed.
	err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
		WithEventType(types.JournalEventRevenueEarned).
		WithSource(types.RevRecEntityTypeSubscription, "subs_1").
		WithBusinessDate(day(1)).WithCustomerID("cust_1").WithCurrency("usd").
		WithEntryStatus(types.JournalEntryStatusDraft).
		WithLines([]*domainJournal.Line{
			seats(-200, types.LedgerAccountDeferredRevenue),
			seats(-100, types.LedgerAccountUnbilledReceivable),
			seats(300, types.LedgerAccountRevenue),
		}).
		Build()})
	require.NoError(t, err)

	invoice := func(id string, amount int64, voidedOn time.Time) domainAccounting.Invoice {
		return domainAccounting.Invoice{ID: id, CustomerID: "cust_1", ContractID: "contract_1", Currency: "usd", FinalizedOn: day(2), VoidedOn: voidedOn,
			Total: d(amount), EarnedOverTimeLines: []domainAccounting.Line{{POBID: "pob_seats", Amount: d(amount)}}}
	}
	standalone := domainAccounting.Invoice{ID: "inv_3", CustomerID: "cust_1", Currency: "usd", FinalizedOn: day(2), Total: d(50),
		EarnedOverTimeLines: []domainAccounting.Line{{InvoiceLineItemID: "l_3", Amount: d(50)}}}
	oneOff := domainAccounting.Invoice{ID: "inv_4", CustomerID: "cust_1", Currency: "usd", FinalizedOn: day(2), Total: d(20),
		EarnedWhenBilledLines: []domainAccounting.Line{{Amount: d(20)}}}
	billing := billingStub{invoice("inv_1", 500, day(3)), invoice("inv_2", 100, time.Time{}), standalone, oneOff}
	revenue := &revenueStub{}
	svc := NewAccountingService(testutil.NewMockPostgresClient(nil), journal, billing, revenue)

	apply := func(events ...domainAccounting.Event) {
		require.NoError(t, svc.HandleEvents(ctx, HandleEventsRequest{Events: events}))
	}
	finalized := func(id string) domainAccounting.Event {
		return domainAccounting.Event{Type: types.JournalEventInvoiceFinalized, SourceID: id}
	}
	voided := func(id string) domainAccounting.Event {
		return domainAccounting.Event{Type: types.JournalEventInvoiceVoided, SourceID: id}
	}
	balance := func(account types.LedgerAccountKey) string {
		sums, err := store.SumEntryLines(ctx, &journalRepo.EntrySumFilter{POBIDs: []string{"pob_seats"}, Accounts: []types.LedgerAccountKey{account}})
		require.NoError(t, err)
		total := decimal.Zero
		for _, sum := range sums {
			total = total.Add(account.NormalBalance(sum.Net))
		}
		return total.String()
	}

	// Deferred starts at -200; the finalizes bring it to 400 and the void takes its full 500.
	apply(finalized("inv_1"), voided("inv_1"))
	assert.Equal(t, []revrecsvc.RecognitionRunRequest{{Scope: domainJournal.Scope{ContractID: "contract_1"}}}, revenue.runs, "its contract, once")
	apply(finalized("inv_2"))
	assert.Equal(t, "-100", balance(types.LedgerAccountDeferredRevenue))
	assert.Equal(t, "100", balance(types.LedgerAccountUnbilledReceivable))

	// A standalone invoice recalculates only itself; a one-off invoice recalculates nothing.
	revenue.runs = nil
	apply(finalized("inv_3"))
	apply(finalized("inv_4"))
	assert.Equal(t, []revrecsvc.RecognitionRunRequest{{Scope: domainJournal.Scope{InvoiceID: "inv_3"}}}, revenue.runs)
	entriesOf := func(invoiceID string) map[types.JournalEventType]*domainJournal.Entry {
		entries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SourceEntityIDs: []string{invoiceID}})
		require.NoError(t, err)
		require.Len(t, entries, 2)
		byEvent := map[types.JournalEventType]*domainJournal.Entry{}
		for _, e := range entries {
			byEvent[e.EventType()] = e
		}
		return byEvent
	}
	byEvent := entriesOf("inv_1")
	assert.Equal(t, byEvent[types.JournalEventInvoiceFinalized].ID(), byEvent[types.JournalEventInvoiceVoided].ReversalOf())
	assert.Equal(t, "2026-01-03", byEvent[types.JournalEventInvoiceVoided].BusinessDate().Format(time.DateOnly))

	// The same events again keep their rows.
	apply(finalized("inv_1"), voided("inv_1"))
	assert.Equal(t, "-100", balance(types.LedgerAccountDeferredRevenue))
	assert.Equal(t, "100", balance(types.LedgerAccountUnbilledReceivable))
	assert.Equal(t, byEvent[types.JournalEventInvoiceFinalized].ID(), entriesOf("inv_1")[types.JournalEventInvoiceFinalized].ID())

	// The invoice now reads 400: its entries change in place, so the void still names the finalize entry.
	billing[0] = invoice("inv_1", 400, day(3))
	apply(finalized("inv_1"), voided("inv_1"))
	replaced := entriesOf("inv_1")
	assert.Equal(t, byEvent[types.JournalEventInvoiceFinalized].ID(), replaced[types.JournalEventInvoiceFinalized].ID())
	assert.Equal(t, replaced[types.JournalEventInvoiceFinalized].ID(), replaced[types.JournalEventInvoiceVoided].ReversalOf())
	assert.Equal(t, "400", replaced[types.JournalEventInvoiceFinalized].Lines()[0].Amount().String())
	assert.Equal(t, "-100", balance(types.LedgerAccountDeferredRevenue))
	assert.Equal(t, "100", balance(types.LedgerAccountUnbilledReceivable))
}

// e.g. a live invoice of 500 whose total reads 1: it is reported, and starts no revenue run.
func TestHandleEventsUnbalancedDocument(t *testing.T) {
	ctx := testutil.SetupContext()
	periods := testutil.NewInMemoryAccountingPeriodStore()
	journal := journalsvc.NewJournalService(testutil.NewInMemoryJournalStore(periods), accountingperiodsvc.NewAccountingPeriodService(periods))
	line := domainAccounting.Line{POBID: "pob_seats", Amount: decimal.NewFromInt(500)}
	billing := billingStub{domainAccounting.Invoice{ID: "inv_1", CustomerID: "cust_1", ContractID: "contract_1", Currency: "usd",
		FinalizedOn: time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC), Total: decimal.NewFromInt(1), EarnedOverTimeLines: []domainAccounting.Line{line}}}
	revenue := &revenueStub{}
	svc := NewAccountingService(testutil.NewMockPostgresClient(nil), journal, billing, revenue)

	err := svc.HandleEvents(ctx, HandleEventsRequest{Events: []domainAccounting.Event{{Type: types.JournalEventInvoiceFinalized, SourceID: "inv_1"}}})

	require.ErrorIs(t, err, domainJournal.ErrUnitFailed)
	assert.Empty(t, revenue.runs)
}

// e.g. the daily run: every document posted, then the environment's revenue once.
func TestHandleEventsWithScope(t *testing.T) {
	ctx := testutil.SetupContext()
	invoice := func(id string) domainAccounting.Invoice {
		return domainAccounting.Invoice{ID: id, CustomerID: "cust_1", ContractID: "contract_1", Currency: "usd",
			FinalizedOn: time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC), Total: decimal.NewFromInt(100),
			EarnedOverTimeLines: []domainAccounting.Line{{POBID: "pob_seats", Amount: decimal.NewFromInt(100)}}}
	}
	finalized := func(ids ...string) []domainAccounting.Event {
		var events []domainAccounting.Event
		for _, id := range ids {
			events = append(events, domainAccounting.Event{Type: types.JournalEventInvoiceFinalized, SourceID: id})
		}
		return events
	}
	environment := domainJournal.Scope{EnvironmentID: types.GetEnvironmentID(ctx)}
	since := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	// e.g. its lines add up to 100, but it bills 90. Its entry from an earlier, good post must stay.
	unbalanced := invoice("inv_unbalanced")
	unbalanced.Total = decimal.NewFromInt(90)

	tests := []struct {
		name       string
		events     []domainAccounting.Event
		writeErr   error
		wantPosted []string
		wantFailed []string
		wantPosts  int
	}{
		{name: "every document is posted", events: finalized("inv_1", "inv_2"), wantPosted: []string{"inv_1", "inv_2", "inv_unbalanced"}, wantPosts: 1},
		{name: "the bad documents are left out and reported, the rest of the batch is posted in the same write",
			events:     finalized("inv_1", "inv_no_obligation", "inv_unbalanced", "inv_2"),
			wantPosted: []string{"inv_1", "inv_2", "inv_unbalanced"}, wantFailed: []string{"document inv_no_obligation", "document inv_unbalanced"}, wantPosts: 1},
		{name: "a batch of only bad documents writes nothing", events: finalized("inv_no_obligation", "inv_unbalanced"),
			wantPosted: []string{"inv_unbalanced"}, wantFailed: []string{"document inv_no_obligation", "document inv_unbalanced"}},
		{name: "a failed write is not a bad document, so the run is retried", events: finalized("inv_1", "inv_2"), writeErr: assert.AnError,
			wantPosted: []string{"inv_unbalanced"}, wantPosts: 1},
		{name: "no events still recalculates revenue, which is also earned as time passes", wantPosted: []string{"inv_unbalanced"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			periods := testutil.NewInMemoryAccountingPeriodStore()
			store := testutil.NewInMemoryJournalStore(periods)
			journal := &countedJournal{JournalService: journalsvc.NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periods)), writeErr: tt.writeErr}
			require.NoError(t, journal.JournalService.Post(ctx, &journalRepo.Filter{SourceEntityIDs: []string{"inv_unbalanced"}}, invoice("inv_unbalanced").Entries()))
			billing := &countedBilling{billingStub: billingStub{invoice("inv_1"), invoice("inv_2"), unbalanced}}
			revenue := &revenueStub{}
			svc := NewAccountingService(testutil.NewMockPostgresClient(nil), journal, billing, revenue)

			err := svc.HandleEvents(ctx, HandleEventsRequest{Events: tt.events, Scope: environment, Since: since})
			switch {
			case tt.writeErr != nil:
				require.ErrorIs(t, err, tt.writeErr)
				require.NotErrorIs(t, err, domainJournal.ErrUnitFailed)
			case len(tt.wantFailed) == 0:
				require.NoError(t, err)
			default:
				require.ErrorIs(t, err, domainJournal.ErrUnitFailed)
				for _, failed := range tt.wantFailed {
					require.ErrorContains(t, err, failed)
				}
			}
			assert.Equal(t, lo.Ternary(len(tt.events) > 0, 1, 0), billing.loads, "one load for the batch")
			assert.Equal(t, tt.wantPosts, journal.posts, "one write for the batch")

			entries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
			require.NoError(t, err)
			var posted []string
			for _, e := range entries {
				posted = append(posted, e.SourceEntityID())
			}
			assert.ElementsMatch(t, tt.wantPosted, posted)
			assert.Equal(t, []revrecsvc.RecognitionRunRequest{{Since: since, Scope: environment}}, revenue.runs, "one revenue run, for the scope")
		})
	}
}
