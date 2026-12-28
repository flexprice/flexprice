package journal

import (
	"context"
	"fmt"
	"testing"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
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
		require.Len(t, bySource["pob_change"].Lines(), 2)
		for _, l := range bySource["pob_change"].Lines() {
			require.True(t, l.Amount().Equal(decimal.NewFromInt(250)), "%s takes the new amount", l.Account())
		}
		require.Contains(t, bySource, "pob_new")
		require.NotContains(t, bySource, "pob_remove")
		_, err = store.Get(ctx, removedID)
		require.True(t, ierr.IsNotFound(err))
	})

	t.Run("a preview with two invoice lines of one product takes new amounts in place, line by line", func(t *testing.T) {
		svc, store, _ := setup(t)
		filter := &journalRepo.Filter{SourceEntityIDs: []string{"inv_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}
		preview := func(amountA, amountB int64, productB string) *domainJournal.Entry {
			a, b := decimal.NewFromInt(amountA), decimal.NewFromInt(amountB)
			return domainJournal.NewBuilder(nil).
				WithEventType(types.JournalEventRevenueEarned).
				WithSource(types.RevRecEntityTypeInvoice, "inv_1").
				WithBusinessDate(oct31).
				WithCustomerID("cust_1").
				WithCurrency("usd").
				WithEntryStatus(types.JournalEntryStatusPreview).
				WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
					{Account: types.LedgerAccountDeferredRevenue, Amount: a.Neg(), ProductID: "prod_a", InvoiceLineItemID: "line_a"},
					{Account: types.LedgerAccountRevenue, Amount: a, ProductID: "prod_a", InvoiceLineItemID: "line_a"},
					{Account: types.LedgerAccountDeferredRevenue, Amount: b.Neg(), ProductID: productB, InvoiceLineItemID: "line_b"},
					{Account: types.LedgerAccountRevenue, Amount: b, ProductID: productB, InvoiceLineItemID: "line_b"},
				})).
				Build()
		}
		amounts := func(e *domainJournal.Entry) map[string]string {
			return lo.SliceToMap(e.Lines(), func(l *domainJournal.Line) (string, string) {
				return string(l.Account()) + ":" + l.InvoiceLineItemID() + ":" + l.ProductID(), l.Amount().String()
			})
		}

		id, err := svc.Post(ctx, preview(100, 50, "prod_a"))
		require.NoError(t, err)

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(120, 30, "prod_a")}))
		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID(), "the preview keeps its row")
		require.Equal(t, map[string]string{
			"deferred_revenue:line_a:prod_a": "120", "revenue:line_a:prod_a": "120",
			"deferred_revenue:line_b:prod_a": "30", "revenue:line_b:prod_a": "30",
		}, amounts(saved[0]))
		lineIDs := lo.Map(saved[0].Lines(), func(l *domainJournal.Line, _ int) string { return l.ID() })

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(120, 30, "prod_a")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID())
		require.Equal(t, lineIDs, lo.Map(saved[0].Lines(), func(l *domainJournal.Line, _ int) string { return l.ID() }), "a second run writes nothing")

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(30, 120, "prod_a")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID())
		require.Equal(t, "30", amounts(saved[0])["revenue:line_a:prod_a"], "amounts swapped between the lines are a change")
		require.Equal(t, "120", amounts(saved[0])["revenue:line_b:prod_a"])

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(30, 120, "prod_c")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.NotEqual(t, id, saved[0].ID(), "a line that changes product is written again, not updated")
		require.Equal(t, "120", amounts(saved[0])["revenue:line_b:prod_c"])
	})

	t.Run("a preview with one changed line among many writes only that line's rows", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := &previewWrites{InMemoryJournalStore: testutil.NewInMemoryJournalStore(periodStore)}
		svc := NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))
		filter := &journalRepo.Filter{SourceEntityIDs: []string{"inv_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}
		preview := func(amountOfLine3 int64) *domainJournal.Entry {
			var postings []domainJournal.Posting
			for i := 0; i < 5; i++ {
				amount := decimal.NewFromInt(100)
				if i == 3 {
					amount = decimal.NewFromInt(amountOfLine3)
				}
				lineID := fmt.Sprintf("line_%d", i)
				postings = append(postings,
					domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: amount.Neg(), InvoiceLineItemID: lineID},
					domainJournal.Posting{Account: types.LedgerAccountRevenue, Amount: amount, InvoiceLineItemID: lineID},
				)
			}
			return domainJournal.NewBuilder(nil).
				WithEventType(types.JournalEventRevenueEarned).
				WithSource(types.RevRecEntityTypeInvoice, "inv_1").
				WithBusinessDate(oct31).
				WithCustomerID("cust_1").
				WithCurrency("usd").
				WithEntryStatus(types.JournalEntryStatusPreview).
				WithLines(domainJournal.LinesFrom(postings)).
				Build()
		}

		id, err := svc.Post(ctx, preview(100))
		require.NoError(t, err)
		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(100)}))
		require.Empty(t, store.written, "an unchanged preview writes nothing")

		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(40)}))
		require.ElementsMatch(t, []string{"debit deferred_revenue line_3 40", "credit revenue line_3 40"}, store.written)

		saved, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.Len(t, saved.Lines(), 10, "the other lines stay on the entry")
		for _, l := range saved.Lines() {
			want := lo.Ternary(l.InvoiceLineItemID() == "line_3", "40", "100")
			require.Equal(t, want, l.Amount().String(), "%s %s", l.Account(), l.InvoiceLineItemID())
		}

		store.written = nil
		require.NoError(t, svc.ReplaceNonFinalized(ctx, filter, []*domainJournal.Entry{preview(-40)}))
		require.ElementsMatch(t, []string{"credit deferred_revenue line_3 40", "debit revenue line_3 40"}, store.written, "a line that only changes side is written")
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

// previewWrites records the lines handed to UpdatePreviewLines, which is each row the repository writes.
type previewWrites struct {
	*testutil.InMemoryJournalStore
	written []string
}

func (p *previewWrites) UpdatePreviewLines(ctx context.Context, entryID string, lines []*domainJournal.Line) error {
	for _, l := range lines {
		p.written = append(p.written, string(l.Direction())+" "+string(l.Account())+" "+l.InvoiceLineItemID()+" "+l.Amount().String())
	}
	return p.InMemoryJournalStore.UpdatePreviewLines(ctx, entryID, lines)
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
