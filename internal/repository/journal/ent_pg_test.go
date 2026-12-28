//go:build pgintegration

package journal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent/journalline"
	"github.com/flexprice/flexprice/internal/config"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	accountingPeriodRepo "github.com/flexprice/flexprice/internal/repository/accountingperiod"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// newPGClient connects to local Postgres; each run gets its own environment.
func newPGClient(t *testing.T) (context.Context, postgres.IClient, *logger.Logger, string) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)

	runID := types.GenerateUUIDWithPrefix("jt")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID)
	return ctx, postgres.NewClient(clients, log, nil), log, runID
}

func TestCreateWithLines(t *testing.T) {
	ctx, client, log, runID := newPGClient(t)
	repo := NewRepository(client, log)

	line := func(account types.LedgerAccountKey, direction types.JournalDirection, amount int64) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).
			WithAccount(account).
			WithDirection(direction).
			WithAmount(decimal.NewFromInt(amount)).
			Build()
	}
	entry := func(key string, lines ...*domainJournal.Line) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
			WithEventType(types.JournalEventInvoiceFinalized).
			WithSource(types.RevRecEntityTypeInvoice, "inv_"+runID).
			WithIdempotencyKey(key).
			WithAccountingPeriodID("acct_period_" + runID).
			WithBusinessDate(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).
			WithCustomerID("cust_" + runID).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(lines).
			WithCreatedAt(time.Now().UTC()).
			Build()
	}
	balanced := func() []*domainJournal.Line {
		return []*domainJournal.Line{
			line(types.LedgerAccountReceivable, types.JournalDirectionDebit, 118),
			line(types.LedgerAccountDeferredRevenue, types.JournalDirectionCredit, 100),
			line(types.LedgerAccountTaxPayable, types.JournalDirectionCredit, 18),
		}
	}
	key := "invoice_finalized:inv_" + runID
	first := entry(key, balanced()...)

	tests := []struct {
		name    string
		entry   *domainJournal.Entry
		wantID  string
		wantErr bool
	}{
		{name: "first post", entry: first, wantID: first.ID()},
		{name: "same key returns the posted entry", entry: entry(key, balanced()...), wantID: first.ID()},
		{name: "no key never conflicts", entry: entry("", balanced()...)},
		{name: "no key never conflicts again", entry: entry("", balanced()...)},
		{name: "unbalanced", entry: entry("other:"+runID,
			line(types.LedgerAccountReceivable, types.JournalDirectionDebit, 10),
			line(types.LedgerAccountRevenue, types.JournalDirectionCredit, 9)), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := repo.CreateWithLines(ctx, tt.entry)
			if tt.wantErr {
				require.True(t, ierr.IsValidation(err), err)
				return
			}
			id := tt.entry.ID()
			if tt.wantID != "" && tt.wantID != id {
				require.True(t, ierr.IsAlreadyExists(err), err)
				id, err = repo.GetIDByIdempotencyKey(ctx, key)
			}
			require.NoError(t, err)
			require.Equal(t, lo.Ternary(tt.wantID == "", tt.entry.ID(), tt.wantID), id)
			lines, err := client.Reader(ctx).JournalLine.Query().Where(journalline.JournalEntryID(id)).All(ctx)
			require.NoError(t, err)
			require.Len(t, lines, len(tt.entry.Lines()), "a repeat writes no new lines")
		})
	}

	got, err := repo.Get(ctx, first.ID())
	require.NoError(t, err)
	require.Len(t, got.Lines(), 3)
	require.Equal(t, key, got.IdempotencyKey())

	count, err := repo.Count(ctx, NewFilter())
	require.NoError(t, err)
	require.Equal(t, 3, count)

	byAccount := NewFilter()
	byAccount.Accounts = []types.LedgerAccountKey{types.LedgerAccountTaxPayable}
	byAccount.SourceEntityIDs = []string{"inv_" + runID}
	listed, err := repo.List(ctx, byAccount)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	require.Len(t, listed[0].Lines(), 3)

	byAccount.Accounts = []types.LedgerAccountKey{types.LedgerAccountCash}
	listed, err = repo.List(ctx, byAccount)
	require.NoError(t, err)
	require.Empty(t, listed)

	// The subscription's invoice, a payment to it and its credit note source entries; another invoice does not.
	exec := func(query string, args ...any) {
		_, err := client.Writer(ctx).ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	tenantID, envID, now := types.GetTenantID(ctx), types.GetEnvironmentID(ctx), time.Now().UTC()
	invoiceSQL := `INSERT INTO invoices (id, tenant_id, environment_id, created_at, updated_at, customer_id, subscription_id, invoice_type, currency, amount_due, amount_paid, amount_remaining)
		VALUES ($1, $2, $3, $4, $4, $5, $6, 'SUBSCRIPTION', 'usd', 0, 0, 0)`
	exec(invoiceSQL, "inv_"+runID, tenantID, envID, now, "cust_"+runID, "subs_"+runID)
	exec(invoiceSQL, "inv_other_"+runID, tenantID, envID, now, "cust_"+runID, "subs_other_"+runID)
	exec(`INSERT INTO payments (id, tenant_id, environment_id, created_at, updated_at, idempotency_key, destination_type, destination_id, payment_method_type, amount, currency, payment_status)
		VALUES ($1, $2, $3, $4, $4, $1, 'INVOICE', $5, 'OFFLINE', 0, 'usd', 'SUCCEEDED')`, "pay_"+runID, tenantID, envID, now, "inv_"+runID)
	exec(`INSERT INTO credit_notes (id, tenant_id, environment_id, created_at, updated_at, invoice_id, customer_id, subscription_id, credit_note_number, credit_note_type, reason, memo, currency, total_amount)
		VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $1, 'ADJUSTMENT', 'DUPLICATE', '', 'usd', 0)`, "cn_"+runID, tenantID, envID, now, "inv_"+runID, "cust_"+runID, "subs_"+runID)
	sourced := func(sourceType types.RevRecEntityType, sourceID string) {
		e := entry("", balanced()...)
		require.NoError(t, repo.CreateWithLines(ctx, domainJournal.NewBuilder(e).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
			WithSource(sourceType, sourceID).
			Build()))
	}
	sourced(types.RevRecEntityTypePayment, "pay_"+runID)
	sourced(types.RevRecEntityTypeCreditNote, "cn_"+runID)
	sourced(types.RevRecEntityTypeInvoice, "inv_other_"+runID)

	for _, tt := range []struct {
		name          string
		subscriptions []string
		want          int
	}{
		{name: "the subscription's invoice, payment and credit note", subscriptions: []string{"subs_" + runID}, want: 5},
		{name: "the other subscription's invoice", subscriptions: []string{"subs_other_" + runID}, want: 1},
		{name: "an unknown subscription", subscriptions: []string{"subs_none_" + runID}, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bySubscription := NewFilter()
			bySubscription.SubscriptionIDs = tt.subscriptions
			listed, err := repo.List(ctx, bySubscription)
			require.NoError(t, err)
			require.Len(t, listed, tt.want)
			count, err := repo.Count(ctx, bySubscription)
			require.NoError(t, err)
			require.Equal(t, tt.want, count)
		})
	}
}

// TestSumLines: acme invoices 1,300 in Jan and earns 200; in Feb beta invoices 100 and each earns 100.
func TestSumLines(t *testing.T) {
	ctx, client, log, runID := newPGClient(t)
	repo := NewRepository(client, log)
	periods := accountingPeriodRepo.NewRepository(client, log)

	month := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }
	period := func(m time.Month) string {
		p, err := periods.GetOrCreate(ctx, month(m, 1))
		require.NoError(t, err)
		return p.ID()
	}
	jan, feb, mar := period(time.January), period(time.February), period(time.March)
	now := time.Now().UTC()

	line := func(account types.LedgerAccountKey, direction types.JournalDirection, amount int64, pobID string) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).
			WithAccount(account).
			WithDirection(direction).
			WithAmount(decimal.NewFromInt(amount)).
			WithPOBID(pobID).
			WithProductID(strings.Replace(pobID, "pob_", "prod_", 1)).
			Build()
	}
	debit := func(account types.LedgerAccountKey, amount int64, pobID string) *domainJournal.Line {
		return line(account, types.JournalDirectionDebit, amount, pobID)
	}
	credit := func(account types.LedgerAccountKey, amount int64, pobID string) *domainJournal.Line {
		return line(account, types.JournalDirectionCredit, amount, pobID)
	}
	post := func(eventType types.JournalEventType, periodID string, businessDate time.Time, customerID, contractID, currency string, createdAt time.Time, lines ...*domainJournal.Line) string {
		id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)
		require.NoError(t, repo.CreateWithLines(ctx, domainJournal.NewBuilder(nil).
			WithID(id).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, "inv_"+runID).
			WithAccountingPeriodID(periodID).
			WithBusinessDate(businessDate).
			WithCustomerID(customerID).
			WithContractID(contractID).
			WithCurrency(currency).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(lines).
			WithCreatedAt(createdAt).
			Build()))
		return id
	}
	deferred, unbilled, ar := types.LedgerAccountDeferredRevenue, types.LedgerAccountUnbilledReceivable, types.LedgerAccountReceivable
	_, err := client.Writer(ctx).ExecContext(ctx, `INSERT INTO invoices (id, tenant_id, environment_id, created_at, updated_at, customer_id, subscription_id, invoice_type, currency, amount_due, amount_paid, amount_remaining)
		VALUES ($4, $1, $2, $3, $3, 'cust_acme', $5, 'SUBSCRIPTION', 'usd', 0, 0, 0)`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), now, "inv_"+runID, "subs_"+runID)
	require.NoError(t, err)

	post(types.JournalEventInvoiceFinalized, jan, month(time.January, 1), "cust_acme", "contract_1", "usd", now,
		debit(ar, 1300, ""), credit(deferred, 1200, "pob_annual"), credit(deferred, 100, "pob_monthly"))
	post(types.JournalEventRevenueOffset, jan, month(time.January, 31), "cust_acme", "contract_1", "usd", now,
		debit(deferred, 100, "pob_annual"), debit(deferred, 100, "pob_monthly"), credit(unbilled, 100, "pob_annual"), credit(unbilled, 100, "pob_monthly"))
	post(types.JournalEventInvoiceFinalized, feb, month(time.February, 1), "cust_beta", "contract_2", "usd", now,
		debit(ar, 100, ""), credit(deferred, 100, "pob_beta"))
	post(types.JournalEventRevenueOffset, feb, month(time.February, 28), "cust_acme", "contract_1", "usd", now,
		debit(deferred, 100, "pob_annual"), credit(unbilled, 100, "pob_annual"))
	post(types.JournalEventRevenueOffset, feb, month(time.February, 28), "cust_beta", "contract_2", "usd", now,
		debit(deferred, 100, "pob_beta"), credit(unbilled, 100, "pob_beta"))
	// Dated in January but posted to February, as when January is closed.
	post(types.JournalEventCreditNoteFinalized, feb, month(time.January, 20), "cust_acme", "contract_1", "usd", now,
		debit(types.LedgerAccountContraRevenue, 10, ""), credit(ar, 10, ""))
	// Excluded unless the case says otherwise: after the range, another currency, created after as_of.
	post(types.JournalEventInvoiceFinalized, mar, month(time.March, 1), "cust_acme", "contract_1", "usd", now,
		debit(ar, 999, ""), credit(deferred, 999, "pob_annual"))
	post(types.JournalEventInvoiceFinalized, jan, month(time.January, 1), "cust_acme", "contract_1", "eur", now,
		debit(ar, 500, ""), credit(deferred, 500, "pob_annual"))
	post(types.JournalEventRevenueOffset, feb, month(time.February, 28), "cust_acme", "contract_1", "usd", now.Add(time.Hour),
		debit(deferred, 50, "pob_annual"), credit(unbilled, 50, "pob_annual"))
	// Posted before as_of and replaced after it, as a recalculation does.
	replaced := post(types.JournalEventRevenueEarned, feb, month(time.February, 28), "cust_acme", "contract_1", "usd", now.Add(-time.Hour),
		debit(unbilled, 30, "pob_annual"), credit(types.LedgerAccountRevenue, 30, "pob_annual"))
	require.NoError(t, repo.SoftDeleteNonFinalized(ctx, []string{replaced}))

	febDeferred := func(edit func(f *SumFilter)) *SumFilter {
		f := &SumFilter{
			Currency:     "usd",
			PeriodStart:  month(time.February, 1),
			PeriodEnd:    month(time.February, 1),
			Accounts:     []types.LedgerAccountKey{deferred},
			CreatedAtLTE: &now,
		}
		edit(f)
		return f
	}
	tests := []struct {
		name   string
		filter *SumFilter
		want   []string
	}{
		{
			name:   "opening folds January, February by event type",
			filter: febDeferred(func(f *SumFilter) {}),
			want: []string{
				"opening|deferred_revenue|||||1100",
				"2026-02|deferred_revenue|invoice_finalized||||100",
				"2026-02|deferred_revenue|revenue_offset||||-200",
			},
		},
		{
			name: "grouped by customer and contract",
			filter: febDeferred(func(f *SumFilter) {
				f.GroupBy = []types.RevenueReportGroupBy{types.RevenueReportGroupByCustomer, types.RevenueReportGroupByContract}
			}),
			want: []string{
				"opening|deferred_revenue||cust_acme|contract_1||1100",
				"2026-02|deferred_revenue|invoice_finalized|cust_beta|contract_2||100",
				"2026-02|deferred_revenue|revenue_offset|cust_acme|contract_1||-100",
				"2026-02|deferred_revenue|revenue_offset|cust_beta|contract_2||-100",
			},
		},
		{
			name: "grouped by POB, filtered to one",
			filter: febDeferred(func(f *SumFilter) {
				f.GroupBy = []types.RevenueReportGroupBy{types.RevenueReportGroupByPOB}
				f.POBIDs = []string{"pob_annual"}
			}),
			want: []string{
				"opening|deferred_revenue||||pob_annual|1100",
				"2026-02|deferred_revenue|revenue_offset|||pob_annual|-100",
			},
		},
		{
			name: "grouped by product, filtered to one",
			filter: febDeferred(func(f *SumFilter) {
				f.GroupBy = []types.RevenueReportGroupBy{types.RevenueReportGroupByProduct}
				f.ProductIDs = []string{"prod_annual"}
			}),
			want: []string{
				"opening|deferred_revenue||||prod_annual|1100",
				"2026-02|deferred_revenue|revenue_offset|||prod_annual|-100",
			},
		},
		{
			name:   "filtered by customer",
			filter: febDeferred(func(f *SumFilter) { f.CustomerIDs = []string{"cust_beta"} }),
			want: []string{
				"2026-02|deferred_revenue|invoice_finalized||||100",
				"2026-02|deferred_revenue|revenue_offset||||-100",
			},
		},
		{
			name:   "filtered by the subscription of their invoice",
			filter: febDeferred(func(f *SumFilter) { f.SubscriptionIDs = []string{"subs_" + runID} }),
			want: []string{
				"opening|deferred_revenue|||||1100",
				"2026-02|deferred_revenue|invoice_finalized||||100",
				"2026-02|deferred_revenue|revenue_offset||||-200",
			},
		},
		{
			name:   "filtered by another subscription",
			filter: febDeferred(func(f *SumFilter) { f.SubscriptionIDs = []string{"subs_other_" + runID} }),
			want:   []string{},
		},
		{
			name:   "exclude opening: only the requested months",
			filter: febDeferred(func(f *SumFilter) { f.ExcludeOpening = true }),
			want: []string{
				"2026-02|deferred_revenue|invoice_finalized||||100",
				"2026-02|deferred_revenue|revenue_offset||||-200",
			},
		},
		{
			name:   "without as_of, later entries count",
			filter: febDeferred(func(f *SumFilter) { f.CreatedAtLTE = nil }),
			want: []string{
				"opening|deferred_revenue|||||1100",
				"2026-02|deferred_revenue|invoice_finalized||||100",
				"2026-02|deferred_revenue|revenue_offset||||-250",
			},
		},
		{
			name:   "as of a cutoff, an entry replaced after it still counts",
			filter: febDeferred(func(f *SumFilter) { f.Accounts = []types.LedgerAccountKey{types.LedgerAccountRevenue} }),
			want:   []string{"2026-02|revenue|revenue_earned||||30"},
		},
		{
			name: "without as_of, a replaced entry does not count",
			filter: febDeferred(func(f *SumFilter) {
				f.Accounts = []types.LedgerAccountKey{types.LedgerAccountRevenue}
				f.CreatedAtLTE = nil
			}),
			want: []string{},
		},
		{
			name: "a line counts in its entry's period, not its business date",
			filter: febDeferred(func(f *SumFilter) {
				f.PeriodStart = month(time.January, 1)
				f.Accounts = []types.LedgerAccountKey{types.LedgerAccountContraRevenue}
			}),
			want: []string{"2026-02|contra_revenue|credit_note_finalized||||-10"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sums, err := repo.SumLines(ctx, tt.filter)
			require.NoError(t, err)
			require.Equal(t, tt.want, lo.Map(sums, func(s *LineSum, _ int) string { return sumRow(s) }))
		})
	}
}

// sumRow renders a LineSum as period|account|event|customer|contract|pob or product|net.
func sumRow(s *LineSum) string {
	period := lo.TernaryF(s.PeriodStart == nil, func() string { return "opening" }, func() string { return s.PeriodStart.Format("2006-01") })
	return strings.Join([]string{
		period, string(s.Account), string(s.EventType),
		lo.FromPtr(s.CustomerID), lo.FromPtr(s.ContractID), lo.FromPtr(lo.CoalesceOrEmpty(s.POBID, s.ProductID)), s.Net.String(),
	}, "|")
}

// TestSumEntryLines: an invoice defers 300 across two POBs, a preview earns 100 of pob_a, and a deleted draft is ignored.
func TestSumEntryLines(t *testing.T) {
	ctx, client, log, runID := newPGClient(t)
	repo := NewRepository(client, log)

	line := func(account types.LedgerAccountKey, direction types.JournalDirection, amount int64, pobID string) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).
			WithAccount(account).
			WithDirection(direction).
			WithAmount(decimal.NewFromInt(amount)).
			WithPOBID(pobID).
			Build()
	}
	post := func(eventType types.JournalEventType, status types.JournalEntryStatus, day int, lines ...*domainJournal.Line) *domainJournal.Entry {
		entry := domainJournal.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, "inv_"+runID).
			WithAccountingPeriodID("acct_period_" + runID).
			WithBusinessDate(time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)).
			WithCustomerID("cust_" + runID).
			WithCurrency("usd").
			WithEntryStatus(status).
			WithLines(lines).
			WithCreatedAt(time.Now().UTC()).
			Build()
		require.NoError(t, repo.CreateWithLines(ctx, entry))
		return entry
	}
	deferred, revenue, ar := types.LedgerAccountDeferredRevenue, types.LedgerAccountRevenue, types.LedgerAccountReceivable
	debit, credit := types.JournalDirectionDebit, types.JournalDirectionCredit
	pobA, pobB := "pob_a_"+runID, "pob_b_"+runID

	invoice := post(types.JournalEventInvoiceFinalized, types.JournalEntryStatusDraft, 1,
		line(ar, debit, 300, ""), line(deferred, credit, 200, pobA), line(deferred, credit, 100, pobB))
	preview := post(types.JournalEventRevenueEarned, types.JournalEntryStatusPreview, 31,
		line(deferred, debit, 100, pobA), line(revenue, credit, 100, pobA))
	deleted := post(types.JournalEventRevenueEarned, types.JournalEntryStatusDraft, 15,
		line(deferred, debit, 50, pobA), line(revenue, credit, 50, pobA))
	require.NoError(t, repo.SoftDeleteNonFinalized(ctx, []string{deleted.ID()}))

	row := func(s *EntryLineSum) string {
		return strings.Join([]string{s.EntryID, string(s.EntryStatus), s.BusinessDate.Format("01-02"), string(s.Account), s.POBID, s.Net.String(), s.Debit.String()}, "|")
	}
	tests := []struct {
		name   string
		filter *EntrySumFilter
		want   []string
	}{
		{
			name:   "nets each entry, account and POB in business-date order",
			filter: &EntrySumFilter{POBIDs: []string{pobA, pobB}},
			want: []string{
				invoice.ID() + "|draft|01-01|deferred_revenue|" + pobA + "|200|0",
				invoice.ID() + "|draft|01-01|deferred_revenue|" + pobB + "|100|0",
				preview.ID() + "|preview|01-31|deferred_revenue|" + pobA + "|-100|100",
				preview.ID() + "|preview|01-31|revenue|" + pobA + "|100|0",
			},
		},
		{
			name:   "statuses and accounts narrow the lines",
			filter: &EntrySumFilter{Accounts: []types.LedgerAccountKey{deferred}, EntryStatuses: []types.JournalEntryStatus{types.JournalEntryStatusDraft}, SourceEntityType: types.RevRecEntityTypeInvoice, SourceEntityIDs: []string{"inv_" + runID}},
			want: []string{
				invoice.ID() + "|draft|01-01|deferred_revenue|" + pobA + "|200|0",
				invoice.ID() + "|draft|01-01|deferred_revenue|" + pobB + "|100|0",
			},
		},
		{
			name:   "a line without a POB groups under an empty one",
			filter: &EntrySumFilter{Accounts: []types.LedgerAccountKey{ar}, SourceEntityIDs: []string{"inv_" + runID}},
			want:   []string{invoice.ID() + "|draft|01-01|accounts_receivable||-300|300"},
		},
		{
			name:   "the entry's currency and customer match",
			filter: &EntrySumFilter{Accounts: []types.LedgerAccountKey{ar}, Currency: "usd", CustomerIDs: []string{"cust_" + runID}},
			want:   []string{invoice.ID() + "|draft|01-01|accounts_receivable||-300|300"},
		},
		{name: "another currency matches nothing", filter: &EntrySumFilter{Currency: "eur"}, want: []string{}},
		{name: "another customer matches nothing", filter: &EntrySumFilter{CustomerIDs: []string{"cust_other_" + runID}}, want: []string{}},
		{name: "a subscription without these invoices matches nothing", filter: &EntrySumFilter{SubscriptionIDs: []string{"subs_" + runID}}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sums, err := repo.SumEntryLines(ctx, tt.filter)
			require.NoError(t, err)
			require.Equal(t, tt.want, lo.Map(sums, func(s *EntryLineSum, _ int) string { return row(s) }))
		})
	}

	t.Run("a preview's amounts change in place", func(t *testing.T) {
		lines := lo.Map(preview.Lines(), func(l *domainJournal.Line, _ int) *domainJournal.Line {
			return domainJournal.NewLineBuilder(l).WithAmount(decimal.NewFromInt(120)).Build()
		})
		require.NoError(t, repo.UpdatePreviewLines(ctx, preview.ID(), lines))
		got, err := repo.Get(ctx, preview.ID())
		require.NoError(t, err)
		for _, l := range got.Lines() {
			require.Equal(t, "120", l.Amount().String())
		}
	})

	t.Run("a draft's lines cannot change", func(t *testing.T) {
		err := repo.UpdatePreviewLines(ctx, invoice.ID(), invoice.Lines())
		require.True(t, ierr.IsValidation(err), err)
	})
}

func TestSetLineProduct(t *testing.T) {
	ctx, client, log, runID := newPGClient(t)
	repo := NewRepository(client, log)

	post := func(sourceID, pobID, invoiceLineItemID string) string {
		var lines []*domainJournal.Line
		for _, direction := range []types.JournalDirection{types.JournalDirectionDebit, types.JournalDirectionCredit} {
			lines = append(lines, domainJournal.NewLineBuilder(nil).
				WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).
				WithAccount(types.LedgerAccountDeferredRevenue).
				WithDirection(direction).
				WithAmount(decimal.NewFromInt(100)).
				WithProductID("prod_old").
				WithPOBID(pobID).
				WithInvoiceLineItemID(invoiceLineItemID).
				Build())
		}
		id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)
		require.NoError(t, repo.CreateWithLines(ctx, domainJournal.NewBuilder(nil).
			WithID(id).
			WithEventType(types.JournalEventInvoiceFinalized).
			WithSource(types.RevRecEntityTypeInvoice, sourceID).
			WithAccountingPeriodID("acct_period_"+runID).
			WithBusinessDate(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).
			WithCustomerID("cust_"+runID).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusFinalized).
			WithLines(lines).
			WithCreatedAt(time.Now().UTC()).
			Build()))
		return id
	}

	want := map[string]string{
		post("inv_1", "", "line_1"):      "prod_new",
		post("inv_1", "", "line_2"):      "prod_old",
		post("inv_1", "pob_1", "line_1"): "prod_old",
		post("inv_2", "", "line_1"):      "prod_old",
	}

	otherEnv := types.SetEnvironmentID(ctx, "env_other_"+runID)
	require.NoError(t, repo.SetLineProduct(otherEnv, []string{"inv_1"}, []string{"line_1"}, "prod_leak"))
	require.NoError(t, repo.SetLineProduct(ctx, []string{"inv_1"}, []string{"line_1"}, "prod_new"))

	for id, product := range want {
		entry, err := repo.Get(ctx, id)
		require.NoError(t, err)
		require.Len(t, entry.Lines(), 2)
		for _, line := range entry.Lines() {
			require.Equal(t, product, line.ProductID())
			require.True(t, line.Amount().Equal(decimal.NewFromInt(100)))
		}
	}
}
