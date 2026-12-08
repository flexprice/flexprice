package journal

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestPost(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	oct17 := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)

	line := func(account types.LedgerAccountKey, direction types.JournalDirection) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).WithAccount(account).WithDirection(direction).WithAmount(decimal.NewFromInt(100)).Build()
	}
	entry := func(eventType types.JournalEventType, sourceID string, debit, credit types.LedgerAccountKey) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, sourceID).
			WithBusinessDate(oct17).
			WithCustomerID("cust_1").
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines([]*domainJournal.Line{line(debit, types.JournalDirectionDebit), line(credit, types.JournalDirectionCredit)}).
			Build()
	}
	invoiceEntry := func(sourceID string) *domainJournal.Entry {
		return entry(types.JournalEventInvoiceFinalized, sourceID, types.LedgerAccountReceivable, types.LedgerAccountDeferredRevenue)
	}
	recognitionEntry := func() *domainJournal.Entry {
		return entry(types.JournalEventRevenueEarned, "pob_1", types.LedgerAccountUnbilledReceivable, types.LedgerAccountRevenue)
	}

	tests := []struct {
		name     string
		entries  []*domainJournal.Entry
		wantKeys []string
	}{
		{name: "billing event posts with its key", entries: []*domainJournal.Entry{invoiceEntry("inv_1")}, wantKeys: []string{"invoice_finalized:inv_1"}},
		{name: "same billing event posts once", entries: []*domainJournal.Entry{invoiceEntry("inv_1"), invoiceEntry("inv_1")}, wantKeys: []string{"invoice_finalized:inv_1"}},
		{name: "recognition posts every time without a key", entries: []*domainJournal.Entry{recognitionEntry(), recognitionEntry()}, wantKeys: []string{"", ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			periodStore := testutil.NewInMemoryAccountingPeriodStore()
			store := testutil.NewInMemoryJournalStore(periodStore)
			periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
			svc := NewJournalService(store, periods)

			var ids []string
			for _, e := range tt.entries {
				id, err := svc.Post(ctx, e)
				require.NoError(t, err)
				ids = append(ids, id)
			}
			require.Len(t, lo.Uniq(ids), len(tt.wantKeys), "a repeated billing event returns the posted entry's ID")

			october, err := periods.PeriodFor(ctx, oct17)
			require.NoError(t, err)
			saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, saved, len(tt.wantKeys))
			for i, e := range saved {
				require.Equal(t, tt.wantKeys[i], e.IdempotencyKey())
				require.Equal(t, october.ID(), e.AccountingPeriodID())
				require.NotEmpty(t, e.ID())
				require.False(t, e.CreatedAt().IsZero())
				for _, l := range e.Lines() {
					require.NotEmpty(t, l.ID())
				}
			}
		})
	}

	t.Run("unbalanced entry is rejected", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := testutil.NewInMemoryJournalStore(periodStore)
		svc := NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))
		e := domainJournal.NewBuilder(invoiceEntry("inv_2")).
			WithLines([]*domainJournal.Line{line(types.LedgerAccountReceivable, types.JournalDirectionDebit)}).
			Build()
		_, err := svc.Post(ctx, e)
		require.Error(t, err)
	})

	t.Run("missing entry_status is rejected", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := testutil.NewInMemoryJournalStore(periodStore)
		svc := NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))
		e := domainJournal.NewBuilder(invoiceEntry("inv_missing_status")).WithEntryStatus("").Build()
		_, err := svc.Post(ctx, e)
		require.Error(t, err)
	})

	t.Run("PostBatch posts multiple balanced entries", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := testutil.NewInMemoryJournalStore(periodStore)
		svc := NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))

		require.NoError(t, svc.PostBatch(ctx, []*domainJournal.Entry{invoiceEntry("inv_b1"), recognitionEntry()}))
		saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
		require.NoError(t, err)
		require.Len(t, saved, 2)
	})
}

func TestReplaceNonFinalized(t *testing.T) {
	ctx := testutil.SetupContext()
	oct31 := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)

	recEntry := func(sourceID string, amount string, status types.JournalEntryStatus, reverseLines bool) *domainJournal.Entry {
		amt := decimal.RequireFromString(amount)
		lines := []*domainJournal.Line{
			domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountDeferredRevenue).WithDirection(types.JournalDirectionDebit).WithAmount(amt).WithPOBID(sourceID).Build(),
			domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountRevenue).WithDirection(types.JournalDirectionCredit).WithAmount(amt).WithPOBID(sourceID).Build(),
		}
		if reverseLines {
			lines = []*domainJournal.Line{lines[1], lines[0]}
		}
		return domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(types.RevRecEntityTypePOB, sourceID).
			WithBusinessDate(oct31).
			WithCustomerID("cust_1").
			WithContractID("contract_1").
			WithCurrency("usd").
			WithEntryStatus(status).
			WithLines(lines).
			Build()
	}

	setup := func(t *testing.T) (JournalService, *testutil.InMemoryJournalStore, accountingperiodsvc.AccountingPeriodService) {
		t.Helper()
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := testutil.NewInMemoryJournalStore(periodStore)
		periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
		return NewJournalService(store, periods), store, periods
	}

	t.Run("inserts new entries when none exist", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "100", types.JournalEntryStatusPreview, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, types.JournalEntryStatusPreview, saved[0].EntryStatus())
	})

	t.Run("skips unchanged entries regardless of line order or decimal scale", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		origID, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "100.00", types.JournalEntryStatusPreview, true),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, origID, saved[0].ID())
	})

	t.Run("keeps unchanged, updates a changed preview in place, deletes removed, and inserts new", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		unchangedID, err := svc.Post(ctx, recEntry("pob_keep", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)
		changedID, err := svc.Post(ctx, recEntry("pob_change", "200", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)
		removedID, err := svc.Post(ctx, recEntry("pob_remove", "300", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_keep", "100", types.JournalEntryStatusPreview, false),
			recEntry("pob_change", "250", types.JournalEntryStatusPreview, false),
			recEntry("pob_new", "400", types.JournalEntryStatusPreview, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 3)

		bySource := lo.KeyBy(saved, func(e *domainJournal.Entry) string { return e.SourceEntityID() })
		require.Equal(t, unchangedID, bySource["pob_keep"].ID())
		require.Equal(t, changedID, bySource["pob_change"].ID(), "a changed preview keeps its row")
		require.True(t, bySource["pob_change"].Lines()[0].Amount().Equal(decimal.NewFromInt(250)))
		require.Contains(t, bySource, "pob_new")
		require.NotContains(t, bySource, "pob_remove")
		_, err = store.Get(ctx, removedID)
		require.True(t, ierr.IsNotFound(err))
	})

	t.Run("replaces a changed draft rather than updating it", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		draftID, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusDraft, false))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "150", types.JournalEntryStatusDraft, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.NotEqual(t, draftID, saved[0].ID())
		require.True(t, saved[0].Lines()[0].Amount().Equal(decimal.NewFromInt(150)))
	})

	t.Run("replaces preview with draft when status changes", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		previewID, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "100", types.JournalEntryStatusDraft, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.NotEqual(t, previewID, saved[0].ID())
		require.Equal(t, types.JournalEntryStatusDraft, saved[0].EntryStatus())
	})

	t.Run("deletes all matching entries when desired list is empty", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		_, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, nil))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, saved)
	})

	t.Run("refuses when any matched target is finalized", func(t *testing.T) {
		svc, store, periods := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		draftID, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusDraft, false))
		require.NoError(t, err)
		period, err := periods.PeriodFor(ctx, oct31)
		require.NoError(t, err)
		require.NoError(t, svc.MarkFinalized(ctx, period.ID()))

		err = svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "150", types.JournalEntryStatusDraft, false),
		})
		require.True(t, ierr.IsValidation(err))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, draftID, saved[0].ID())
		require.Equal(t, types.JournalEntryStatusFinalized, saved[0].EntryStatus())
	})

	t.Run("another environment cannot delete the entry", func(t *testing.T) {
		svc, store, _ := setup(t)
		id, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusDraft, false))
		require.NoError(t, err)

		otherEnv := types.SetEnvironmentID(ctx, "env_other")
		require.NoError(t, store.SoftDeleteNonFinalized(otherEnv, []string{id}))
		_, err = store.Get(otherEnv, id)
		require.True(t, ierr.IsNotFound(err))
		_, err = store.Get(ctx, id)
		require.NoError(t, err)
	})

	t.Run("validation errors leave existing entries untouched", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}}
		existingID, err := svc.Post(ctx, recEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.True(t, ierr.IsValidation(svc.ReplaceNonFinalized(ctx, nil, nil)))
		require.True(t, ierr.IsValidation(svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "100", "", false),
		})))
		require.True(t, ierr.IsValidation(svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{
			recEntry("pob_1", "100", types.JournalEntryStatusFinalized, false),
		})))

		unbalanced := domainJournal.NewBuilder(recEntry("pob_1", "100", types.JournalEntryStatusPreview, false)).
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountRevenue).WithDirection(types.JournalDirectionCredit).WithAmount(decimal.NewFromInt(100)).Build(),
			}).Build()
		require.Error(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{unbalanced}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, existingID, saved[0].ID())
	})
}

func TestMarkFinalized(t *testing.T) {
	ctx := testutil.SetupContext()
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	svc := NewJournalService(store, periods)

	oct31 := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	nov30 := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	makeEntry := func(date time.Time, sourceID string, status types.JournalEntryStatus) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(types.RevRecEntityTypePOB, sourceID).
			WithBusinessDate(date).
			WithCustomerID("cust_1").
			WithCurrency("usd").
			WithEntryStatus(status).
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountDeferredRevenue).WithDirection(types.JournalDirectionDebit).WithAmount(decimal.NewFromInt(100)).Build(),
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountRevenue).WithDirection(types.JournalDirectionCredit).WithAmount(decimal.NewFromInt(100)).Build(),
			}).
			Build()
	}

	require.True(t, ierr.IsValidation(svc.MarkFinalized(ctx, "")))

	octDraftID, err := svc.Post(ctx, makeEntry(oct31, "pob_oct_draft", types.JournalEntryStatusDraft))
	require.NoError(t, err)
	octPreviewID, err := svc.Post(ctx, makeEntry(oct31, "pob_oct_preview", types.JournalEntryStatusPreview))
	require.NoError(t, err)
	novDraftID, err := svc.Post(ctx, makeEntry(nov30, "pob_nov_draft", types.JournalEntryStatusDraft))
	require.NoError(t, err)

	octPeriod, err := periods.PeriodFor(ctx, oct31)
	require.NoError(t, err)
	require.NoError(t, svc.MarkFinalized(ctx, octPeriod.ID()))

	octDraft, err := store.Get(ctx, octDraftID)
	require.NoError(t, err)
	require.Equal(t, types.JournalEntryStatusFinalized, octDraft.EntryStatus())

	octPreview, err := store.Get(ctx, octPreviewID)
	require.NoError(t, err)
	require.Equal(t, types.JournalEntryStatusPreview, octPreview.EntryStatus())

	novDraft, err := store.Get(ctx, novDraftID)
	require.NoError(t, err)
	require.Equal(t, types.JournalEntryStatusDraft, novDraft.EntryStatus())
}

const testSubscriptionID = "subs_1"

var (
	finalizedAt = time.Date(2026, 10, 31, 20, 0, 0, 0, time.UTC) // Nov 1 in IST
	voidedAt    = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
)

func TestGetJournalEntries(t *testing.T) {
	ctx := testutil.SetupContext()
	svc, _ := postLifecycle(t, ctx)

	tests := []struct {
		name      string
		filter    *journalRepo.Filter
		wantCount int
	}{
		{name: "all", filter: journalRepo.NewFilter(), wantCount: 4},
		{name: "by event type", filter: &journalRepo.Filter{EventTypes: []types.JournalEventType{types.JournalEventPaymentSucceeded}}, wantCount: 1},
		{name: "by account", filter: &journalRepo.Filter{Accounts: []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue}}, wantCount: 2},
		{name: "by POB", filter: &journalRepo.Filter{POBIDs: []string{"pob_1"}}, wantCount: 2},
		{name: "by source", filter: &journalRepo.Filter{SourceEntityType: types.RevRecEntityTypeInvoice, SourceEntityIDs: []string{"inv_1"}}, wantCount: 2},
		{name: "by contract", filter: &journalRepo.Filter{ContractIDs: []string{"contract_1"}}, wantCount: 4},
		{name: "by other customer", filter: &journalRepo.Filter{CustomerIDs: []string{"cust_2"}}, wantCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.GetJournalEntries(ctx, tt.filter)
			require.NoError(t, err)
			require.Len(t, resp.Items, tt.wantCount)
		})
	}

	t.Run("get with lines", func(t *testing.T) {
		list, err := svc.GetJournalEntries(ctx, &journalRepo.Filter{EventTypes: []types.JournalEventType{types.JournalEventInvoiceVoided}})
		require.NoError(t, err)
		require.Len(t, list.Items, 1)

		got, err := svc.GetJournalEntry(ctx, list.Items[0].ID)
		require.NoError(t, err)
		require.Len(t, got.Lines, 2)
		require.NotEmpty(t, got.ReversalOf)

		_, err = svc.GetJournalEntry(ctx, "je_missing")
		require.True(t, ierr.IsNotFound(err))
	})
}

func requireReversal(t *testing.T, saved []*domainJournal.Entry, reverse, original types.JournalEventType) {
	byType := lo.KeyBy(saved, func(e *domainJournal.Entry) types.JournalEventType { return e.EventType() })
	if r, ok := byType[reverse]; ok {
		require.Equal(t, byType[original].ID(), r.ReversalOf())
	}
}

type testSources struct {
	taxes       []*taxapplied.TaxApplied
	invoices    []*invoice.Invoice
	creditNotes []*creditnote.CreditNote
	payments    []*payment.Payment
	refunds     []*refund.Refund
	pob1        *domainPOB.PerformanceObligation
	pobs        []*domainPOB.PerformanceObligation
	prices      []*price.Price
}

func testPOB1(amount decimal.Decimal, end time.Time) *domainPOB.PerformanceObligation {
	return domainPOB.NewBuilder(nil).WithID("pob_1").WithContractID("contract_1").WithProductID("prod_1").
		WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationPeriodEven).
		WithAllocatedAmount(amount).WithServiceStart(inIST(time.January, 1)).WithServiceEnd(lo.ToPtr(end)).
		WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()
}

func linePrice(sli *string) *string {
	if sli == nil {
		return nil
	}
	return lo.ToPtr("price_" + *sli)
}

func newTestService(t *testing.T, ctx context.Context, src testSources) (JournalService, BillingJournalService, *testutil.InMemoryJournalStore) {
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()

	ist := "Asia/Kolkata"
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: testSubscriptionID, Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID(testSubscriptionID).WithStatus(types.StatusPublished).Build()))
	// A contract made per subscription before contract upload, with no document; revenue recognition ignores it.
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_legacy", Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, contracts.CreateWithAssociation(ctx, domainContract.NewBuilder(nil).WithID("contract_legacy").WithCustomerID("cust_1").
		WithCurrency("usd").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build(),
		domainContract.NewAssociationBuilder(nil).WithID("contract_assoc_legacy").WithEntityType(types.RevRecEntityTypeSubscription).
			WithEntityID("subs_legacy").WithStatus(types.StatusPublished).Build()))
	prices := testutil.NewInMemoryPriceStore()
	require.NoError(t, prices.Create(ctx, &price.Price{ID: "price_sli_1", ProductID: "prod_1", Type: types.PRICE_TYPE_FIXED,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BaseModel: types.GetDefaultBaseModel(ctx)}))
	pob1 := src.pob1
	if pob1 == nil {
		pob1 = testPOB1(decimal.NewFromInt(1200), inIST(time.January, 1).AddDate(1, 0, 0))
	}
	require.NoError(t, pobs.Create(ctx, pob1))
	for _, p := range src.pobs {
		require.NoError(t, pobs.Create(ctx, p))
	}
	for _, pr := range src.prices {
		require.NoError(t, prices.Create(ctx, pr))
	}

	taxes := testutil.NewInMemoryTaxAppliedStore()
	for _, ta := range src.taxes {
		require.NoError(t, taxes.Create(ctx, ta))
	}
	invoices := testutil.NewInMemoryInvoiceStore()
	for _, inv := range src.invoices {
		require.NoError(t, invoices.CreateWithLineItems(ctx, inv))
	}
	creditNotes := testutil.NewInMemoryCreditNoteStore()
	for _, cn := range src.creditNotes {
		require.NoError(t, creditNotes.CreateWithLineItems(ctx, cn))
	}
	payments := testutil.NewInMemoryPaymentStore()
	for _, p := range src.payments {
		require.NoError(t, payments.Create(ctx, p))
	}
	refunds := testutil.NewInMemoryRefundStore()
	for _, r := range src.refunds {
		require.NoError(t, refunds.Create(ctx, r))
	}

	settingsStore := testutil.NewInMemorySettingsStore()
	pobService := pobsvc.NewPerformanceObligationService(pobs, contracts, subs, invoices, taxes, prices, settingsStore, store)
	journal := NewJournalService(store, periods)
	billing := NewBillingJournalService(testutil.NewMockPostgresClient(nil), journal, store, pobService, contracts, subs, customers, invoices, creditNotes, payments, refunds, taxes)
	return journal, billing, store
}

func lineSummary(e *domainJournal.Entry) []string {
	return lo.Map(e.Lines(), func(l *domainJournal.Line, _ int) string {
		return strings.TrimSpace(fmt.Sprintf("%s %s %s %s", l.Direction(), l.Account(), l.Amount(), l.POBID()))
	})
}

func inIST(m time.Month, day int) time.Time {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	return time.Date(2026, m, day, 0, 0, 0, 0, ist)
}

func subscriptionInvoice(ctx context.Context, id string, invoiceType types.InvoiceType, amount int64, finalizedAt, periodStart, periodEnd time.Time) *invoice.Invoice {
	return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), InvoiceType: invoiceType,
		InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", Subtotal: decimal.NewFromInt(amount), Total: decimal.NewFromInt(amount),
		FinalizedAt: lo.ToPtr(finalizedAt), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{{ID: id + "_line", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(amount),
			PeriodStart: lo.ToPtr(periodStart), PeriodEnd: lo.ToPtr(periodEnd), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}}}
}
