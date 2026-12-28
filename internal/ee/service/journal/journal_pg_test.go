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

	id, err := postOne(ctx, svc, domainJournal.NewBuilder(nil).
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
