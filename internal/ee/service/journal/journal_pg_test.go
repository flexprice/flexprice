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
