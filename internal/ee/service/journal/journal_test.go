package journal

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/accountingperiod"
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

func postOne(ctx context.Context, svc JournalService, e *domainJournal.Entry) (string, error) {
	all := &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()}
	before, err := svc.GetJournalEntries(ctx, all)
	if err != nil {
		return "", err
	}
	if err := svc.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{e}); err != nil {
		return "", err
	}
	after, err := svc.GetJournalEntries(ctx, all)
	if err != nil {
		return "", err
	}
	had := lo.Map(before.Items, func(e *dto.JournalEntryResponse, _ int) string { return e.ID })
	added, _ := lo.Find(after.Items, func(e *dto.JournalEntryResponse) bool { return !lo.Contains(had, e.ID) })
	return added.ID, nil
}

func TestPostSavesEntries(t *testing.T) {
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
		{name: "recognition posts without a key", entries: []*domainJournal.Entry{recognitionEntry(), recognitionEntry()}, wantKeys: []string{"", ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			periodStore := testutil.NewInMemoryAccountingPeriodStore()
			store := testutil.NewInMemoryJournalStore(periodStore)
			periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
			svc := NewJournalService(store, periods)

			require.NoError(t, svc.Post(ctx, testutil.NoJournalEntries, tt.entries))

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
		require.Error(t, svc.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{e}))
	})

	t.Run("missing entry_status is rejected", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := testutil.NewInMemoryJournalStore(periodStore)
		svc := NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))
		e := domainJournal.NewBuilder(invoiceEntry("inv_missing_status")).WithEntryStatus("").Build()
		require.Error(t, svc.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{e}))
	})
}

var oct31 = time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)

func replaceEntry(sourceID string, amount string, status types.JournalEntryStatus, reverseLines bool) *domainJournal.Entry {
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

func newReplaceService(t *testing.T) (JournalService, *testutil.InMemoryJournalStore, accountingperiodsvc.AccountingPeriodService) {
	t.Helper()
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	return NewJournalService(store, periods), store, periods
}

func TestPost(t *testing.T) {
	ctx := testutil.SetupContext()

	t.Run("inserts new entries when none exist", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, types.JournalEntryStatusPreview, saved[0].EntryStatus())
	})

	t.Run("skips unchanged entries regardless of line order or decimal scale", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		origID, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_1", "100.00", types.JournalEntryStatusPreview, true),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, origID, saved[0].ID())
	})

	t.Run("keeps unchanged, updates a changed preview in place, deletes removed, and inserts new", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		unchangedID, err := postOne(ctx, svc, replaceEntry("pob_keep", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)
		changedID, err := postOne(ctx, svc, replaceEntry("pob_change", "200", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)
		removedID, err := postOne(ctx, svc, replaceEntry("pob_remove", "300", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_keep", "100", types.JournalEntryStatusPreview, false),
			replaceEntry("pob_change", "250", types.JournalEntryStatusPreview, false),
			replaceEntry("pob_new", "400", types.JournalEntryStatusPreview, false),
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
}

type periodCalls struct {
	accountingperiodsvc.AccountingPeriodService
	dates []time.Time
}

func (p *periodCalls) PeriodFor(ctx context.Context, businessDate time.Time) (*accountingperiod.AccountingPeriod, error) {
	p.dates = append(p.dates, businessDate)
	return p.AccountingPeriodService.PeriodFor(ctx, businessDate)
}

func TestPostCreatesPeriodsOldestFirst(t *testing.T) {
	_, store, periods := newReplaceService(t)
	calls := &periodCalls{AccountingPeriodService: periods}
	january, february := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)

	err := NewJournalService(store, calls).Post(testutil.SetupContext(), testutil.NoJournalEntries, []*domainJournal.Entry{
		domainJournal.NewBuilder(replaceEntry("pob_1", "100", types.JournalEntryStatusDraft, false)).WithBusinessDate(february).Build(),
		domainJournal.NewBuilder(replaceEntry("pob_2", "100", types.JournalEntryStatusDraft, false)).WithBusinessDate(january).Build(),
	})
	require.NoError(t, err)
	require.Equal(t, []time.Time{january, february}, calls.dates)
}

func TestPostInvoiceLinesInPlace(t *testing.T) {
	ctx := testutil.SetupContext()

	t.Run("a preview with two invoice lines of one product takes new amounts in place, line by line", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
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

		id, err := postOne(ctx, svc, preview(100, 50, "prod_a"))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(120, 30, "prod_a")}))
		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID(), "the preview keeps its row")
		require.Equal(t, map[string]string{
			"deferred_revenue:line_a:prod_a": "120", "revenue:line_a:prod_a": "120",
			"deferred_revenue:line_b:prod_a": "30", "revenue:line_b:prod_a": "30",
		}, amounts(saved[0]))
		lineIDs := lo.Map(saved[0].Lines(), func(l *domainJournal.Line, _ int) string { return l.ID() })

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(120, 30, "prod_a")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID())
		require.Equal(t, lineIDs, lo.Map(saved[0].Lines(), func(l *domainJournal.Line, _ int) string { return l.ID() }), "a second run writes nothing")

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(30, 120, "prod_a")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID())
		require.Equal(t, "30", amounts(saved[0])["revenue:line_a:prod_a"], "amounts swapped between the lines are a change")
		require.Equal(t, "120", amounts(saved[0])["revenue:line_b:prod_a"])

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(30, 120, "prod_c")}))
		saved, err = store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, id, saved[0].ID(), "a line that changes product changes on the same entry")
		require.Equal(t, "120", amounts(saved[0])["revenue:line_b:prod_c"])
	})
}

func TestPostChangesInPlace(t *testing.T) {
	ctx := testutil.SetupContext()

	t.Run("an unchanged entry writes nothing, a changed one changes in place", func(t *testing.T) {
		periodStore := testutil.NewInMemoryAccountingPeriodStore()
		store := &journalWrites{InMemoryJournalStore: testutil.NewInMemoryJournalStore(periodStore)}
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

		id, err := postOne(ctx, svc, preview(100))
		require.NoError(t, err)
		store.written = nil
		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(100)}))
		require.Empty(t, store.written, "an unchanged entry writes nothing")

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{preview(40)}))
		require.Equal(t, []string{"replace lines of " + id}, store.written, "no entry is deleted or created")

		saved, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.Len(t, saved.Lines(), 10)
		for _, l := range saved.Lines() {
			want := lo.Ternary(l.InvoiceLineItemID() == "line_3", "40", "100")
			require.Equal(t, want, l.Amount().String(), "%s %s", l.Account(), l.InvoiceLineItemID())
		}
	})

	t.Run("a changed draft changes in place", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		draftID, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusDraft, false))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_1", "150", types.JournalEntryStatusDraft, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, draftID, saved[0].ID())
		require.True(t, saved[0].Lines()[0].Amount().Equal(decimal.NewFromInt(150)))
	})
}

func TestPostRemovesAndRejects(t *testing.T) {
	ctx := testutil.SetupContext()

	t.Run("replaces preview with draft when status changes", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		previewID, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_1", "100", types.JournalEntryStatusDraft, false),
		}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.NotEqual(t, previewID, saved[0].ID())
		require.Equal(t, types.JournalEntryStatusDraft, saved[0].EntryStatus())
	})

	t.Run("deletes all matching entries when desired list is empty", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}}

		_, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.NoError(t, svc.Post(ctx, filter, nil))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, saved)
	})

	t.Run("another environment cannot delete the entry", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		id, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusDraft, false))
		require.NoError(t, err)

		otherEnv := types.SetEnvironmentID(ctx, "env_other")
		require.NoError(t, store.Delete(otherEnv, []string{id}))
		_, err = store.Get(otherEnv, id)
		require.True(t, ierr.IsNotFound(err))
		_, err = store.Get(ctx, id)
		require.NoError(t, err)
	})

	t.Run("validation errors leave existing entries untouched", func(t *testing.T) {
		svc, store, _ := newReplaceService(t)
		filter := &journalRepo.Filter{ContractIDs: []string{"contract_1"}}
		existingID, err := postOne(ctx, svc, replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false))
		require.NoError(t, err)

		require.True(t, ierr.IsValidation(svc.Post(ctx, nil, nil)))
		require.True(t, ierr.IsValidation(svc.Post(ctx, filter, []*domainJournal.Entry{
			replaceEntry("pob_1", "100", "", false),
		})))

		unbalanced := domainJournal.NewBuilder(replaceEntry("pob_1", "100", types.JournalEntryStatusPreview, false)).
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountRevenue).WithDirection(types.JournalDirectionCredit).WithAmount(decimal.NewFromInt(100)).Build(),
			}).Build()
		require.Error(t, svc.Post(ctx, filter, []*domainJournal.Entry{unbalanced}))

		saved, err := store.List(ctx, filter)
		require.NoError(t, err)
		require.Len(t, saved, 1)
		require.Equal(t, existingID, saved[0].ID())
	})
}

type journalWrites struct {
	*testutil.InMemoryJournalStore
	written []string
}

func (w *journalWrites) CreateWithLines(ctx context.Context, entries ...*domainJournal.Entry) error {
	for _, e := range entries {
		w.written = append(w.written, "create "+e.ID())
	}
	return w.InMemoryJournalStore.CreateWithLines(ctx, entries...)
}

func (w *journalWrites) ReplaceLines(ctx context.Context, entries ...*domainJournal.Entry) error {
	for _, e := range entries {
		w.written = append(w.written, "replace lines of "+e.ID())
	}
	return w.InMemoryJournalStore.ReplaceLines(ctx, entries...)
}

func (w *journalWrites) Delete(ctx context.Context, ids []string) error {
	for _, id := range ids {
		w.written = append(w.written, "delete "+id)
	}
	return w.InMemoryJournalStore.Delete(ctx, ids)
}
