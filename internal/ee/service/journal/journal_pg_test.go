//go:build pgintegration

package journal

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	accountingPeriodRepo "github.com/flexprice/flexprice/internal/repository/accountingperiod"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// TestPostInsideTransaction: voiding a posted invoice re-posts its finalize entry inside the billing transaction.
func TestPostInsideTransaction(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("jt")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID)
	repo := journalRepo.NewRepository(client, log)
	periods := accountingperiodsvc.NewAccountingPeriodService(accountingPeriodRepo.NewRepository(client, log))
	svc := NewJournalService(repo, periods)

	postings := []domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-118)},
		{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(100)},
		{Account: types.LedgerAccountTaxPayable, Amount: decimal.NewFromInt(18)},
	}
	jan15, feb15 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	entry := func(eventType types.JournalEventType, at time.Time, postings []domainJournal.Posting, reversalOf string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, "inv_"+runID).
			WithReversalOf(reversalOf).
			WithBusinessDate(at).
			WithCustomerID("cust_" + runID).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	finalizeID, err := svc.Post(ctx, entry(types.JournalEventInvoiceFinalized, jan15, postings, ""))
	require.NoError(t, err)

	var voidID string
	err = client.WithTx(ctx, func(ctx context.Context) error {
		id, err := svc.Post(ctx, entry(types.JournalEventInvoiceFinalized, jan15, postings, ""))
		if err != nil {
			return err
		}
		require.Equal(t, finalizeID, id, "a repeat returns the posted entry")

		voidID, err = svc.Post(ctx, entry(types.JournalEventInvoiceVoided, feb15, domainJournal.Reversed(postings), finalizeID))
		return err
	})
	require.NoError(t, err)

	got, err := svc.GetJournalEntries(ctx, journalRepo.NewFilter())
	require.NoError(t, err)
	require.Len(t, got.Items, 2)
	require.NotEmpty(t, voidID)

	// Once January is finalized, a delete naming the finalize entry and February's draft void is refused, and the
	// void it already deleted is rolled back.
	period, err := periods.PeriodFor(ctx, jan15)
	require.NoError(t, err)
	require.NoError(t, repo.MarkFinalized(ctx, period.ID()))
	err = repo.SoftDeleteNonFinalized(ctx, []string{finalizeID, voidID})
	require.Error(t, err)
	got, err = svc.GetJournalEntries(ctx, journalRepo.NewFilter())
	require.NoError(t, err)
	require.Len(t, got.Items, 2, "the refused delete rolled back")
	void, err := repo.Get(ctx, voidID)
	require.NoError(t, err)
	require.Equal(t, types.JournalEntryStatusDraft, void.EntryStatus(), "the void stays a draft in February")
}

func TestJournalLinesStoreProductAndInvoiceLine(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("jt")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID)
	repo := journalRepo.NewRepository(client, log)
	svc := NewJournalService(repo, accountingperiodsvc.NewAccountingPeriodService(accountingPeriodRepo.NewRepository(client, log)))

	id, err := svc.Post(ctx, domainJournal.NewBuilder(nil).
		WithEventType(types.JournalEventInvoiceFinalized).
		WithSource(types.RevRecEntityTypeInvoice, "inv_"+runID).
		WithBusinessDate(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)).
		WithCustomerID("cust_"+runID).
		WithCurrency("usd").
		WithEntryStatus(types.JournalEntryStatusDraft).
		WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
			{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-180)},
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(100), ProductID: "prod_a", InvoiceLineItemID: "line_a"},
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(50), ProductID: "prod_a", InvoiceLineItemID: "line_b"},
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(30), POBID: "pob_1", ProductID: "prod_b"},
		})).
		Build())
	require.NoError(t, err)

	want := map[string]string{
		"accounts_receivable|||":          "-180",
		"deferred_revenue||prod_a|line_a": "100",
		"deferred_revenue||prod_a|line_b": "50",
		"deferred_revenue|pob_1|prod_b|":  "30",
	}

	stored, err := repo.Get(ctx, id)
	require.NoError(t, err)
	read := map[string]string{}
	for _, l := range stored.Lines() {
		read[string(l.Account())+"|"+l.POBID()+"|"+l.ProductID()+"|"+l.InvoiceLineItemID()] = l.Net().String()
	}
	require.Equal(t, want, read)

	sums, err := repo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{SourceEntityIDs: []string{"inv_" + runID}})
	require.NoError(t, err)
	summed := map[string]string{}
	for _, s := range sums {
		summed[string(s.Account)+"|"+s.POBID+"|"+s.ProductID+"|"+s.InvoiceLineItemID] = s.Net.String()
	}
	require.Equal(t, want, summed, "one sum per account, POB, product and invoice line")
}
