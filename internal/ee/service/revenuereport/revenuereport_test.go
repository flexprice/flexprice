package revenuereport

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainProduct "github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	"github.com/flexprice/flexprice/internal/ee/service"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type fakeRecognizer struct {
	revrecsvc.RevenueRecognitionService
	contracts *testutil.InMemoryContractStore
	schedules map[string][]*domainJournal.Entry
	asOfs     []time.Time
}

func (f *fakeRecognizer) Forecast(ctx context.Context, req revrecsvc.ForecastRequest) ([]*domainJournal.Entry, error) {
	contracts, err := f.contracts.List(ctx, &contractRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		ContractIDs:      req.Filter.ContractIDs,
		CustomerIDs:      req.Filter.CustomerIDs,
		ContractStatuses: []types.ContractStatus{types.ContractStatusActive, types.ContractStatusEnded},
	})
	if err != nil {
		return nil, err
	}
	f.asOfs = append(f.asOfs, req.AsOf)
	var out []*domainJournal.Entry
	for _, c := range contracts {
		if req.Filter.Currency != "" && c.Currency() != req.Filter.Currency {
			continue
		}
		out = append(out, f.schedules[c.ID()]...)
	}
	return out, nil
}

// newTestService posts the ERD example: acme invoices 1,300 in Jan and earns 200 (100 per POB); in Feb beta invoices 100,
// acme and beta each earn 100, acme pays 1,300, and beta gets a 10 credit note on its POB. Gamma buys a 30 one-off in Jan,
// with no contract or POB.
func newTestService(ctx context.Context, t *testing.T) (RevenueReportService, *fakeRecognizer, *testutil.InMemoryContractStore, journalsvc.JournalService) {
	periods := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periods)

	period := func(m time.Month) string {
		p, err := periods.GetOrCreate(ctx, time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		return p.ID()
	}
	jan, feb := period(time.January), period(time.February)

	line := func(account types.LedgerAccountKey, direction types.JournalDirection, amount int64, pobID string) *domainJournal.Line {
		return domainJournal.NewLineBuilder(nil).
			WithAccount(account).
			WithDirection(direction).
			WithAmount(decimal.NewFromInt(amount)).
			WithPOBID(pobID).
			Build()
	}
	debit := func(account types.LedgerAccountKey, amount int64, pobID string) *domainJournal.Line {
		return line(account, types.JournalDirectionDebit, amount, pobID)
	}
	credit := func(account types.LedgerAccountKey, amount int64, pobID string) *domainJournal.Line {
		return line(account, types.JournalDirectionCredit, amount, pobID)
	}
	post := func(eventType types.JournalEventType, periodID, customerID, contractID string, lines ...*domainJournal.Line) {
		require.NoError(t, store.CreateWithLines(ctx, domainJournal.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, "inv_1").
			WithAccountingPeriodID(periodID).
			WithCustomerID(customerID).
			WithContractID(contractID).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(lines).
			WithCreatedAt(time.Now().UTC()).
			Build()))
	}
	deferred, unbilled, revenue, ar := types.LedgerAccountDeferredRevenue, types.LedgerAccountUnbilledReceivable, types.LedgerAccountRevenue, types.LedgerAccountReceivable
	earn := func(periodID, customerID, contractID, pobID string, amount int64) {
		post(types.JournalEventRevenueEarned, periodID, customerID, contractID, debit(unbilled, amount, pobID), credit(revenue, amount, pobID))
		post(types.JournalEventRevenueOffset, periodID, customerID, contractID, debit(deferred, amount, pobID), credit(unbilled, amount, pobID))
	}

	post(types.JournalEventInvoiceFinalized, jan, "cust_acme", "contract_1",
		debit(ar, 1300, ""), credit(deferred, 1200, "pob_annual"), credit(deferred, 100, "pob_monthly"))
	earn(jan, "cust_acme", "contract_1", "pob_annual", 100)
	earn(jan, "cust_acme", "contract_1", "pob_monthly", 100)
	post(types.JournalEventInvoiceFinalized, feb, "cust_beta", "contract_2", debit(ar, 100, ""), credit(deferred, 100, "pob_beta"))
	earn(feb, "cust_acme", "contract_1", "pob_annual", 100)
	earn(feb, "cust_beta", "contract_2", "pob_beta", 100)
	post(types.JournalEventPaymentSucceeded, feb, "cust_acme", "contract_1", debit(types.LedgerAccountCash, 1300, ""), credit(ar, 1300, ""))
	post(types.JournalEventInvoiceFinalized, jan, "cust_gamma", "", debit(ar, 30, ""), credit(revenue, 30, ""))
	post(types.JournalEventCreditNoteFinalized, feb, "cust_beta", "contract_2", debit(types.LedgerAccountContraRevenue, 10, "pob_beta"), credit(ar, 10, ""))

	contracts := testutil.NewInMemoryContractStore()
	recognizer := &fakeRecognizer{contracts: contracts, schedules: map[string][]*domainJournal.Entry{}}
	journal := journalsvc.NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periods))
	return NewRevenueReportService(journal, recognizer, contracts, nil, nil, nil, nil), recognizer, contracts, journal
}

func TestGetRollforward(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)

	tests := []struct {
		name       string
		req        *dto.RollforwardRequest
		wantTotals []string
		wantItems  []string
		wantTotal  int // pagination total; 0 = no pagination
	}{
		{
			name: "ERD February deferred by customer and contract",
			req: &dto.RollforwardRequest{
				PeriodStart: "2026-02", Currency: "usd",
				GroupBy: []types.RevenueReportGroupBy{types.RevenueReportGroupByCustomer, types.RevenueReportGroupByContract},
			},
			wantTotals: []string{"2026-02|deferred_revenue||||1100|earned:-200,invoiced:100|1000"},
			wantItems: []string{
				"2026-02|deferred_revenue|cust_acme|contract_1||1100|earned:-100|1000",
				"2026-02|deferred_revenue|cust_beta|contract_2||0|earned:-100,invoiced:100|0",
			},
			wantTotal: 2,
		},
		{
			name: "January closing is February opening; no group_by leaves items empty",
			req:  &dto.RollforwardRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"},
			wantTotals: []string{
				"2026-01|deferred_revenue||||0|earned:-200,invoiced:1300|1100",
				"2026-02|deferred_revenue||||1100|earned:-200,invoiced:100|1000",
			},
			wantItems: []string{},
		},
		{
			name: "unbilled is debit-normal: earned adds, the offset counts as invoiced",
			req:  &dto.RollforwardRequest{PeriodStart: "2026-02", Currency: "usd", Accounts: []types.LedgerAccountKey{types.LedgerAccountUnbilledReceivable}},
			wantTotals: []string{
				"2026-02|unbilled_receivable||||0|earned:200,invoiced:-200|0",
			},
			wantItems: []string{},
		},
		{
			name: "receivable: invoiced and payments",
			req: &dto.RollforwardRequest{
				PeriodStart: "2026-02", Currency: "usd",
				Accounts: []types.LedgerAccountKey{types.LedgerAccountReceivable},
			},
			wantTotals: []string{"2026-02|accounts_receivable||||1330|adjustments:-10,invoiced:100,payments:-1300|120"},
			wantItems:  []string{},
		},
		{
			name: "contra revenue by POB: credit note lines carry the credited line's POB",
			req: &dto.RollforwardRequest{
				PeriodStart: "2026-02", Currency: "usd",
				Accounts: []types.LedgerAccountKey{types.LedgerAccountContraRevenue},
				GroupBy:  []types.RevenueReportGroupBy{types.RevenueReportGroupByPOB},
			},
			wantTotals: []string{"2026-02|contra_revenue||||0|adjustments:10|10"},
			wantItems:  []string{"2026-02|contra_revenue|||pob_beta|0|adjustments:10|10"},
			wantTotal:  1,
		},
		{
			name: "revenue by POB",
			req: &dto.RollforwardRequest{
				PeriodStart: "2026-02", Currency: "usd",
				Accounts: []types.LedgerAccountKey{types.LedgerAccountRevenue},
				GroupBy:  []types.RevenueReportGroupBy{types.RevenueReportGroupByPOB},
			},
			wantTotals: []string{"2026-02|revenue||||230|earned:200|430"},
			wantItems: []string{
				"2026-02|revenue||||30||30",
				"2026-02|revenue|||pob_annual|100|earned:100|200",
				"2026-02|revenue|||pob_beta|0|earned:100|100",
				"2026-02|revenue|||pob_monthly|100||100",
			},
			wantTotal: 4,
		},
		{
			name: "paging keeps totals over every group",
			req: &dto.RollforwardRequest{
				PeriodStart: "2026-02", Currency: "usd", Limit: 1, Offset: 1,
				GroupBy: []types.RevenueReportGroupBy{types.RevenueReportGroupByCustomer},
			},
			wantTotals: []string{"2026-02|deferred_revenue||||1100|earned:-200,invoiced:100|1000"},
			wantItems:  []string{"2026-02|deferred_revenue|cust_beta|||0|earned:-100,invoiced:100|0"},
			wantTotal:  2,
		},
		{
			name:       "other currency has nothing",
			req:        &dto.RollforwardRequest{PeriodStart: "2026-02", Currency: "eur"},
			wantTotals: []string{},
			wantItems:  []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.GetRollforward(ctx, tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.wantTotals, lo.Map(resp.Totals, func(r *dto.RollforwardRow, _ int) string { return rowString(r) }))
			require.Equal(t, tt.wantItems, lo.Map(resp.Items, func(r *dto.RollforwardRow, _ int) string { return rowString(r) }))
			if tt.wantTotal == 0 {
				require.Nil(t, resp.Pagination)
				return
			}
			require.Equal(t, tt.wantTotal, resp.Pagination.Total)
		})
	}
}

func TestGetRollforwardValidation(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)
	openMonth := time.Now().UTC().Format("2006-01")

	tests := []struct {
		name string
		req  *dto.RollforwardRequest
	}{
		{name: "bad period format", req: &dto.RollforwardRequest{PeriodStart: "2026-2", Currency: "usd"}},
		{name: "end before start", req: &dto.RollforwardRequest{PeriodStart: "2026-02", PeriodEnd: "2026-01", Currency: "usd"}},
		{name: "open month", req: &dto.RollforwardRequest{PeriodStart: "2026-02", PeriodEnd: openMonth, Currency: "usd"}},
		{name: "unknown account", req: &dto.RollforwardRequest{PeriodStart: "2026-02", Currency: "usd", Accounts: []types.LedgerAccountKey{"sales"}}},
		{name: "unknown group_by", req: &dto.RollforwardRequest{PeriodStart: "2026-02", Currency: "usd", GroupBy: []types.RevenueReportGroupBy{"plan_id"}}},
		{name: "POB grouping on receivable", req: &dto.RollforwardRequest{
			PeriodStart: "2026-02", Currency: "usd",
			Accounts: []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue, types.LedgerAccountReceivable},
			GroupBy:  []types.RevenueReportGroupBy{types.RevenueReportGroupByPOB},
		}},
		{name: "POB filter on receivable", req: &dto.RollforwardRequest{
			PeriodStart: "2026-02", Currency: "usd",
			Accounts: []types.LedgerAccountKey{types.LedgerAccountReceivable},
			POBIDs:   []string{"pob_annual"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.GetRollforward(ctx, tt.req)
			require.True(t, ierr.IsValidation(err), err)
		})
	}
}

// rowString renders a row as period|account|customer|contract|pob|opening|category:amount,...|closing.
func rowString(r *dto.RollforwardRow) string {
	movements := lo.MapToSlice(r.Movements, func(c types.MovementCategory, amount decimal.Decimal) string {
		return string(c) + ":" + amount.String()
	})
	sort.Strings(movements)
	return strings.Join([]string{
		r.Period, string(r.Account), lo.FromPtr(r.CustomerID), lo.FromPtr(r.ContractID), lo.FromPtr(r.POBID),
		r.Opening.String(), strings.Join(movements, ","), r.Closing.String(),
	}, "|")
}

func TestGetWaterfall(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)
	janFeb := func(edit func(r *dto.WaterfallRequest)) *dto.WaterfallRequest {
		r := &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"}
		edit(r)
		return r
	}

	tests := []struct {
		name       string
		req        *dto.WaterfallRequest
		wantTotals string
		wantItems  []string
		wantTotal  int
	}{
		{
			name:       "actual by customer",
			req:        janFeb(func(r *dto.WaterfallRequest) {}),
			wantTotals: "2026-01:230/0/0,2026-02:200/0/0",
			wantItems: []string{
				"cust_acme|2026-01:200/0/0,2026-02:100/0/0",
				"cust_beta|2026-01:0/0/0,2026-02:100/0/0",
				"cust_gamma|2026-01:30/0/0,2026-02:0/0/0",
			},
			wantTotal: 3,
		},
		{
			name:       "by contract: a line without one collects under the null row",
			req:        janFeb(func(r *dto.WaterfallRequest) { r.GroupBy = types.RevenueReportGroupByContract }),
			wantTotals: "2026-01:230/0/0,2026-02:200/0/0",
			wantItems: []string{
				"|2026-01:30/0/0,2026-02:0/0/0",
				"contract_1|2026-01:200/0/0,2026-02:100/0/0",
				"contract_2|2026-01:0/0/0,2026-02:100/0/0",
			},
			wantTotal: 3,
		},
		{
			name:       "by POB",
			req:        janFeb(func(r *dto.WaterfallRequest) { r.GroupBy = types.RevenueReportGroupByPOB }),
			wantTotals: "2026-01:230/0/0,2026-02:200/0/0",
			wantItems: []string{
				"|2026-01:30/0/0,2026-02:0/0/0",
				"pob_annual|2026-01:100/0/0,2026-02:100/0/0",
				"pob_beta|2026-01:0/0/0,2026-02:100/0/0",
				"pob_monthly|2026-01:100/0/0,2026-02:0/0/0",
			},
			wantTotal: 4,
		},
		{
			name:       "filtered by customer",
			req:        janFeb(func(r *dto.WaterfallRequest) { r.CustomerIDs = []string{"cust_beta"} }),
			wantTotals: "2026-01:0/0/0,2026-02:100/0/0",
			wantItems:  []string{"cust_beta|2026-01:0/0/0,2026-02:100/0/0"},
			wantTotal:  1,
		},
		{
			name:       "paging keeps totals over every row",
			req:        janFeb(func(r *dto.WaterfallRequest) { r.Limit, r.Offset = 1, 1 }),
			wantTotals: "2026-01:230/0/0,2026-02:200/0/0",
			wantItems:  []string{"cust_beta|2026-01:0/0/0,2026-02:100/0/0"},
			wantTotal:  3,
		},
		{
			name: "months without revenue",
			req: janFeb(func(r *dto.WaterfallRequest) {
				r.PeriodStart, r.PeriodEnd = "2026-03", "2026-04"
			}),
			wantTotals: "2026-03:0/0/0,2026-04:0/0/0",
			wantItems:  []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.GetWaterfall(ctx, tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.wantTotals, cellsString(resp.Totals))
			require.Equal(t, tt.wantItems, lo.Map(resp.Items, func(r *dto.WaterfallRow, _ int) string {
				key := lo.FromPtr(lo.CoalesceOrEmpty(r.CustomerID, r.ContractID, r.POBID))
				return key + "|" + cellsString(r.Cells)
			}))
			require.Equal(t, tt.wantTotal, resp.Pagination.Total)
		})
	}
}

func TestGetWaterfallValidation(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)

	tests := []struct {
		name string
		req  *dto.WaterfallRequest
	}{
		{name: "missing period_end", req: &dto.WaterfallRequest{PeriodStart: "2026-01", Currency: "usd"}},
		{name: "end before start", req: &dto.WaterfallRequest{PeriodStart: "2026-02", PeriodEnd: "2026-01", Currency: "usd"}},
		{name: "37 months", req: &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2029-01", Currency: "usd"}},
		{name: "unknown group_by", req: &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd", GroupBy: "plan_id"}},
		{name: "blank product", req: &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd", ProductIDs: []string{""}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.GetWaterfall(ctx, tt.req)
			require.True(t, ierr.IsValidation(err), err)
		})
	}

	_, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2028-12", Currency: "usd"})
	require.NoError(t, err, "36 months is allowed")
}

// cellsString renders cells as period:actual/pending/scheduled, comma-separated.
func cellsString(cells []*dto.WaterfallCell) string {
	return strings.Join(lo.Map(cells, func(c *dto.WaterfallCell, _ int) string {
		return c.Period + ":" + c.Revenue.Actual.String() + "/" + c.Revenue.Pending.String() + "/" + c.Revenue.Scheduled.String()
	}), ",")
}

func TestGetWaterfallDetails(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)
	openMonth := time.Now().UTC().Format("2006-01")

	// balances renders cells as period:deferred/unbilled, "-" when empty.
	balances := func(cells []*dto.WaterfallCell) string {
		return strings.Join(lo.Map(cells, func(c *dto.WaterfallCell, _ int) string {
			show := func(d *decimal.Decimal) string {
				return lo.TernaryF(d == nil, func() string { return "-" }, func() string { return d.String() })
			}
			return c.Period + ":" + show(c.Deferred) + "/" + show(c.Unbilled)
		}), ",")
	}

	t.Run("closing balances per customer", func(t *testing.T) {
		resp, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd", Details: true})
		require.NoError(t, err)
		require.Equal(t, "2026-01:1100/0,2026-02:1000/0", balances(resp.Totals))
		require.Equal(t, []string{
			"cust_acme|2026-01:1100/0,2026-02:1000/0",
			"cust_beta|2026-01:0/0,2026-02:0/0",
			"cust_gamma|2026-01:0/0,2026-02:0/0",
		}, lo.Map(resp.Items, func(r *dto.WaterfallRow, _ int) string { return lo.FromPtr(r.CustomerID) + "|" + balances(r.Cells) }))
	})

	t.Run("without details, no balances", func(t *testing.T) {
		resp, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"})
		require.NoError(t, err)
		require.Equal(t, "2026-01:-/-,2026-02:-/-", balances(resp.Totals))
	})

	t.Run("the open month has no balances", func(t *testing.T) {
		resp, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{PeriodStart: "2026-02", PeriodEnd: openMonth, Currency: "usd", Details: true})
		require.NoError(t, err)
		require.Equal(t, "2026-02:1000/0", balances(resp.Totals[:1]))
		require.Equal(t, openMonth+":-/-", balances(resp.Totals[len(resp.Totals)-1:]))
	})
}

func TestGetWaterfallPending(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, journal := newTestService(ctx, t)

	// preview saves a preview entry dated day with one revenue line (negative = debit) and its counter line, as the daily
	// run leaves for the open month.
	preview := func(eventType types.JournalEventType, customerID, contractID, pobID, currency string, day time.Time, amount int64) {
		direction, counter := types.JournalDirectionCredit, types.JournalDirectionDebit
		if amount < 0 {
			direction, counter, amount = counter, direction, -amount
		}
		account := lo.Ternary(eventType == types.JournalEventRevenueEarned, types.LedgerAccountRevenue, types.LedgerAccountUnbilledReceivable)
		err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).WithEventType(eventType).WithSource(types.RevRecEntityTypePOB, pobID).
			WithBusinessDate(day).WithCustomerID(customerID).WithContractID(contractID).WithCurrency(currency).
			WithEntryStatus(types.JournalEntryStatusPreview).
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithAccount(account).WithDirection(direction).WithAmount(decimal.NewFromInt(amount)).WithPOBID(pobID).Build(),
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountDeferredRevenue).WithDirection(counter).WithAmount(decimal.NewFromInt(amount)).WithPOBID(pobID).Build(),
			}).Build()})
		require.NoError(t, err)
	}
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	preview(types.JournalEventRevenueEarned, "cust_acme", "contract_1", "pob_annual", "usd", day(time.February, 28), 40)
	preview(types.JournalEventRevenueOffset, "cust_acme", "contract_1", "pob_annual", "usd", day(time.February, 28), 40)
	preview(types.JournalEventRevenueEarned, "cust_acme", "contract_1", "pob_monthly", "usd", day(time.February, 28), -5)
	preview(types.JournalEventRevenueEarned, "cust_acme", "contract_1", "pob_annual", "usd", day(time.March, 14), 45)
	preview(types.JournalEventRevenueEarned, "cust_beta", "contract_2", "pob_beta", "usd", day(time.February, 28), 10)
	preview(types.JournalEventRevenueEarned, "cust_acme", "contract_eur", "pob_eur", "eur", day(time.February, 28), 999)

	tests := []struct {
		name      string
		req       *dto.WaterfallRequest
		wantItems []string
	}{
		{
			// The dry run schedules nothing here, so scheduled takes back each preview: pending + scheduled is what is left.
			name: "revenue lines of previews land in their month; offsets, other currencies and out-of-range months are left out",
			req:  &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"},
			wantItems: []string{
				"cust_acme|2026-01:200/0/0,2026-02:100/35/-35",
				"cust_beta|2026-01:0/0/0,2026-02:100/10/-10",
				"cust_gamma|2026-01:30/0/0,2026-02:0/0/0",
			},
		},
		{
			name: "by POB, filtered",
			req: &dto.WaterfallRequest{PeriodStart: "2026-02", PeriodEnd: "2026-03", Currency: "usd",
				GroupBy: types.RevenueReportGroupByPOB, POBIDs: []string{"pob_annual"}},
			wantItems: []string{"pob_annual|2026-02:100/40/-40,2026-03:0/45/-45"},
		},
		{
			name:      "only the filtered customer's previews count",
			req:       &dto.WaterfallRequest{PeriodStart: "2026-02", PeriodEnd: "2026-02", Currency: "usd", CustomerIDs: []string{"cust_beta"}},
			wantItems: []string{"cust_beta|2026-02:100/10/-10"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.GetWaterfall(ctx, tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.wantItems, lo.Map(resp.Items, func(r *dto.WaterfallRow, _ int) string {
				return lo.FromPtr(lo.CoalesceOrEmpty(r.CustomerID, r.ContractID, r.POBID)) + "|" + cellsString(r.Cells)
			}))
		})
	}
}

func TestGetWaterfallScheduled(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, recognizer, contracts, journal := newTestService(ctx, t)
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_acme").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	a := domainContract.NewAssociationBuilder(nil).WithID("assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).
		WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, a))

	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := thisMonth.AddDate(0, 1, 0)
	earned := func(day time.Time, amount string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).WithEventType(types.JournalEventRevenueEarned).WithBusinessDate(day).
			WithSource(types.RevRecEntityTypePOB, "pob_annual").WithCustomerID("cust_acme").WithContractID("contract_1").WithCurrency("usd").
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountRevenue).WithDirection(types.JournalDirectionCredit).
					WithAmount(decimal.RequireFromString(amount)).WithPOBID("pob_annual").Build(),
				domainJournal.NewLineBuilder(nil).WithAccount(types.LedgerAccountUnbilledReceivable).WithDirection(types.JournalDirectionDebit).
					WithAmount(decimal.RequireFromString(amount)).WithPOBID("pob_annual").Build(),
			}).Build()
	}
	// As on Mar 15: the daily run previewed the open month to date; a run at the range's end posts the full months.
	err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(earned(thisMonth, "45.16")).WithEntryStatus(types.JournalEntryStatusPreview).Build()})
	require.NoError(t, err)
	recognizer.schedules["contract_1"] = []*domainJournal.Entry{earned(thisMonth.AddDate(0, 1, -1), "100"), earned(nextMonth.AddDate(0, 1, -1), "100")}
	this, next := thisMonth.Format("2006-01"), nextMonth.Format("2006-01")
	rows := func(resp *dto.WaterfallResponse) []string {
		return lo.Map(resp.Items, func(r *dto.WaterfallRow, _ int) string { return lo.FromPtr(r.CustomerID) + "|" + cellsString(r.Cells) })
	}

	resp, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{
		PeriodStart: this, PeriodEnd: next, Currency: "usd", CustomerIDs: []string{"cust_acme"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"cust_acme|" + this + ":0/45.16/54.84," + next + ":0/0/100"}, rows(resp))
	require.Equal(t, "100", resp.Items[0].Cells[0].Revenue.Total.String(), "pending + scheduled is the month's revenue")
	require.Equal(t, []time.Time{nextMonth.AddDate(0, 1, 0).Add(12 * time.Hour)}, recognizer.asOfs,
		"pending is read from the preview, and the one dry run is at noon UTC on the 1st after the range")

	t.Run("a range of ended months runs the dry run at now, so months the daily run has not posted still show", func(t *testing.T) {
		recognizer.asOfs = nil
		asOf := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
		recognizer.schedules["contract_1"] = []*domainJournal.Entry{earned(time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC), "70")}
		resp, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{
			PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd", CustomerIDs: []string{"cust_acme"}, AsOf: &asOf,
		})
		require.NoError(t, err)
		require.Equal(t, []time.Time{asOf}, recognizer.asOfs)
		require.Equal(t, []string{"cust_acme|2026-01:200/0/70,2026-02:100/0/0"}, rows(resp))
	})
}

// e2eStack is the reports over a real journal service and in-memory stores: cust_1 (UTC) with subs_1 under contract_1
// (usd), one POB per subscription line item, each with its own Product and price.
type e2eStack struct {
	t           *testing.T
	ctx         context.Context
	journal     journalsvc.JournalService
	accounting  accountingsvc.AccountingService
	periods     accountingperiodsvc.AccountingPeriodService
	recognition revrecsvc.RevenueRecognitionService
	reports     RevenueReportService
	store       *testutil.InMemoryJournalStore
	invoices    *testutil.InMemoryInvoiceStore
	taxes       *testutil.InMemoryTaxAppliedStore
}

// e2ePOB is a POB on subscription line item sli, amortized by method over [start, end): straight line earning its
// allocated amount, or as consumed earning what it bills.
type e2ePOB struct {
	id, sli    string
	method     types.AmortizationMethod
	start, end time.Time
	allocated  int64
	asConsumed bool
}

func newE2EStack(t *testing.T, pobs ...e2ePOB) *e2eStack {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_e2e")
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	contracts := testutil.NewInMemoryContractStore()
	pobStore := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()
	invoices := testutil.NewInMemoryInvoiceStore()
	taxes := testutil.NewInMemoryTaxAppliedStore()

	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_1", SubscriptionStatus: types.SubscriptionStatusActive, Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx)}))
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()))
	// Each POB has its own Product, billed by price_<sli>.
	prices := testutil.NewInMemoryPriceStore()
	for _, p := range pobs {
		require.NoError(t, prices.Create(ctx, &price.Price{ID: "price_" + p.sli, ProductID: "prod_" + p.sli,
			Type: lo.Ternary(p.asConsumed, types.PRICE_TYPE_USAGE, types.PRICE_TYPE_FIXED), BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			BaseModel: types.GetDefaultBaseModel(ctx)}))
		require.NoError(t, pobStore.Create(ctx, domainPOB.NewBuilder(nil).WithID(p.id).WithContractID(c.ID()).WithProductID("prod_"+p.sli).
			WithRecognitionMethod(lo.Ternary(p.asConsumed, types.RecognitionMethodAsConsumed, types.RecognitionMethodStraightLine)).
			WithAmortizationMethod(p.method).WithAllocatedAmount(decimal.NewFromInt(p.allocated)).WithServiceStart(p.start).WithServiceEnd(lo.ToPtr(p.end)).
			WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()))
	}

	settingsStore := testutil.NewInMemorySettingsStore()
	require.NoError(t, settingsStore.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
		Value: map[string]any{"enabled": true}, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	journal := journalsvc.NewJournalService(store, periods)
	pobService := pobsvc.NewPerformanceObligationService(pobStore, contracts, subs, invoices, testutil.NewInMemoryCreditNoteStore(), taxes, prices, settingsStore, journal)
	recService := revrecsvc.NewRevenueRecognitionService(testutil.NewMockPostgresClient(nil), journal, contractsvc.NewContractService(contracts), pobService, periods,
		contracts, invoices, testutil.NewInMemoryCreditNoteStore(), taxes, subs, customers, settingsStore, nil, nil)
	accounting := accountingsvc.NewAccountingService(testutil.NewMockPostgresClient(nil), journal,
		billingsvc.NewBillingAccountingService(invoices, testutil.NewInMemoryCreditNoteStore(), testutil.NewInMemoryPaymentStore(), testutil.NewInMemoryRefundStore(), taxes, subs, customers, contracts, pobService), recService)
	// Only the annual product exists, so the monthly row shows what a product without a name does.
	products := testutil.NewInMemoryProductStore()
	require.NoError(t, products.Create(ctx, domainProduct.NewBuilder(nil).WithID("prod_sli_annual").WithName("Platform").WithStatus(types.StatusArchived).Build()))
	return &e2eStack{t: t, ctx: ctx, journal: journal, accounting: accounting, periods: periods, recognition: recService, reports: NewRevenueReportService(journal, recService, contracts, subs, invoices, nil, products),
		store: store, invoices: invoices, taxes: taxes}
}

// invoice finalizes and posts a subs_1 invoice with one line on sli over [start, end); edit adjusts it before saving.
func (e *e2eStack) invoice(id, sli string, amount int64, finalized, start, end time.Time, edit func(inv *invoice.Invoice)) *invoice.Invoice {
	inv := &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_1"), InvoiceType: types.InvoiceTypeSubscription,
		InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", Subtotal: decimal.NewFromInt(amount), Total: decimal.NewFromInt(amount),
		FinalizedAt: lo.ToPtr(finalized), EnvironmentID: types.GetEnvironmentID(e.ctx), BaseModel: types.GetDefaultBaseModel(e.ctx),
		LineItems: []*invoice.InvoiceLineItem{{ID: id + "_line", SubscriptionLineItemID: lo.ToPtr(sli), PriceID: lo.ToPtr("price_" + sli), Amount: decimal.NewFromInt(amount),
			PeriodStart: lo.ToPtr(start), PeriodEnd: lo.ToPtr(end), EnvironmentID: types.GetEnvironmentID(e.ctx), BaseModel: types.GetDefaultBaseModel(e.ctx)}}}
	if edit != nil {
		edit(inv)
	}
	require.NoError(e.t, e.invoices.CreateWithLineItems(e.ctx, inv))
	require.NoError(e.t, e.accounting.HandleEvents(e.ctx, accountingsvc.HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)}))
	return inv
}

func (e *e2eStack) recognize(asOf time.Time) {
	require.NoError(e.t, e.recognition.RunRecognition(e.ctx, revrecsvc.RecognitionRunRequest{Scope: domainJournal.Scope{ContractID: "contract_1"}, AsOf: asOf}))
}

// dailyRun runs the daily recognition as of asOf: it posts the ended months still missing and saves the open month to
// date as a preview, which the waterfall reads as pending.
func (e *e2eStack) dailyRun(asOf time.Time) {
	require.NoError(e.t, e.recognition.RunRecognition(e.ctx, revrecsvc.RecognitionRunRequest{AsOf: asOf,
		Scope: domainJournal.Scope{EnvironmentID: types.GetEnvironmentID(e.ctx)}}))
}

// waterfall returns the rows as key|cells and the totals, checking that no dry run saved anything.
func (e *e2eStack) waterfall(req *dto.WaterfallRequest) ([]string, string, *dto.WaterfallResponse) {
	before, err := e.store.Count(e.ctx, journalRepo.NewFilter())
	require.NoError(e.t, err)
	req.Currency = "usd"
	resp, err := e.reports.GetWaterfall(e.ctx, req)
	require.NoError(e.t, err)
	after, err := e.store.Count(e.ctx, journalRepo.NewFilter())
	require.NoError(e.t, err)
	require.Equal(e.t, before, after, "a waterfall posts nothing")
	return lo.Map(resp.Items, func(r *dto.WaterfallRow, _ int) string {
		return lo.FromPtr(lo.CoalesceOrEmpty(r.CustomerID, r.ContractID, r.POBID)) + "|" + cellsString(r.Cells)
	}), cellsString(resp.Totals), resp
}

func utc(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }

// TestReportsERDExample is the ERD's Mar 15 example: $1,200 annual prepaid for the year and $100/month recurring in
// advance for January–March, both period even from Jan 1.
func TestReportsERDExample(t *testing.T) {
	e := newE2EStack(t,
		e2ePOB{id: "pob_annual", sli: "sli_annual", method: types.AmortizationPeriodEven, start: utc(time.January, 1), end: utc(time.January, 1).AddDate(1, 0, 0), allocated: 1200},
		e2ePOB{id: "pob_monthly", sli: "sli_monthly", method: types.AmortizationPeriodEven, start: utc(time.January, 1), end: utc(time.April, 1), allocated: 300})
	e.invoice("inv_annual", "sli_annual", 1200, utc(time.January, 1), utc(time.January, 1), utc(time.January, 1).AddDate(1, 0, 0), nil)
	for m := time.January; m <= time.March; m++ {
		e.invoice("inv_monthly_"+m.String(), "sli_monthly", 100, utc(m, 1), utc(m, 1), utc(m+1, 1), nil)
	}
	e.recognize(utc(time.March, 1).Add(2 * time.Hour))
	e.dailyRun(utc(time.March, 15).Add(2 * time.Hour))

	months := func(from, through time.Month, cell string) []string {
		var cells []string
		for m := from; m <= through; m++ {
			cells = append(cells, utc(m, 1).Format("2006-01")+":"+cell)
		}
		return cells
	}
	join := func(parts ...[]string) string { return strings.Join(lo.Flatten(parts), ",") }

	t.Run("waterfall by POB on Mar 15: January and February actual, March pending and scheduled, the annual scheduled to December", func(t *testing.T) {
		items, totals, _ := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-12",
			GroupBy: types.RevenueReportGroupByPOB, AsOf: lo.ToPtr(utc(time.March, 15))})
		require.Equal(t, []string{
			"pob_annual|" + join(months(time.January, time.February, "100/0/0"), months(time.March, time.March, "0/45.16/54.84"), months(time.April, time.December, "0/0/100")),
			"pob_monthly|" + join(months(time.January, time.February, "100/0/0"), months(time.March, time.March, "0/45.16/54.84"), months(time.April, time.December, "0/0/0")),
		}, items)
		require.Equal(t, join(months(time.January, time.February, "200/0/0"), months(time.March, time.March, "0/90.32/109.68"), months(time.April, time.December, "0/0/100")), totals)
	})

	t.Run("by product, filtered to the archived annual one: the same cells as its POB, with its name", func(t *testing.T) {
		_, totals, resp := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-12",
			GroupBy: types.RevenueReportGroupByProduct, ProductIDs: []string{"prod_sli_annual"}, AsOf: lo.ToPtr(utc(time.March, 15))})
		require.Len(t, resp.Items, 1)
		require.Equal(t, "prod_sli_annual", lo.FromPtr(resp.Items[0].ProductID))
		require.Equal(t, "Platform", lo.FromPtr(resp.Items[0].ProductName))
		require.Equal(t, join(months(time.January, time.February, "100/0/0"), months(time.March, time.March, "0/45.16/54.84"), months(time.April, time.December, "0/0/100")), totals)
	})

	t.Run("details: deferred 1,100 then 1,000; March has not ended", func(t *testing.T) {
		_, _, resp := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-03", Details: true, AsOf: lo.ToPtr(utc(time.March, 15))})
		require.Equal(t, "1100", resp.Totals[0].Deferred.String())
		require.Equal(t, "1000", resp.Totals[1].Deferred.String())
		require.Equal(t, "0", resp.Totals[1].Unbilled.String())
		require.Nil(t, resp.Totals[2].Deferred)
	})

	t.Run("deferred rollforward for February: 1,100 + 100 invoiced − 200 earned = 1,000", func(t *testing.T) {
		resp, err := e.reports.GetRollforward(e.ctx, &dto.RollforwardRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"})
		require.NoError(t, err)
		require.Equal(t, []string{
			"2026-01|deferred_revenue||||0|earned:-200,invoiced:1300|1100",
			"2026-02|deferred_revenue||||1100|earned:-200,invoiced:100|1000",
		}, lo.Map(resp.Totals, func(r *dto.RollforwardRow, _ int) string { return rowString(r) }))
	})

	t.Run("Σ actual equals the revenue balance", func(t *testing.T) {
		_, _, resp := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-12", AsOf: lo.ToPtr(utc(time.March, 15))})
		actual := decimal.Sum(decimal.Zero, lo.Map(resp.Totals, func(c *dto.WaterfallCell, _ int) decimal.Decimal { return c.Revenue.Actual })...)
		balance, err := e.reports.GetRollforward(e.ctx, &dto.RollforwardRequest{PeriodStart: "2026-02", Currency: "usd",
			Accounts: []types.LedgerAccountKey{types.LedgerAccountRevenue}})
		require.NoError(t, err)
		require.Equal(t, balance.Totals[0].Closing.String(), actual.String())
	})

	t.Run("once March is recognized, its pending + scheduled is its actual", func(t *testing.T) {
		e.recognize(utc(time.April, 1).Add(2 * time.Hour))
		_, totals, _ := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-03", PeriodEnd: "2026-04", AsOf: lo.ToPtr(utc(time.April, 1))})
		require.Equal(t, "2026-03:200/0/0,2026-04:0/0/100", totals, "April: the annual is scheduled, the monthly's service has ended")
	})
}

// TestReportsStripeWaterfallExamples runs Stripe's revenue waterfall examples: a 31 USD line for Jul 21 – Aug 20,
// finalized Jul 14, recognized daily as billed (an as-consumed POB).
func TestReportsStripeWaterfallExamples(t *testing.T) {
	jul21, aug21, jul14 := utc(time.July, 21), utc(time.August, 21), utc(time.July, 14)
	report := func(e *e2eStack) []string {
		items, _, _ := e.waterfall(&dto.WaterfallRequest{PeriodStart: "2026-06", PeriodEnd: "2026-09", AsOf: lo.ToPtr(utc(time.October, 1))})
		return items
	}
	stack := func() *e2eStack {
		return newE2EStack(t, e2ePOB{id: "pob_1", sli: "sli_1", method: types.AmortizationDaily, start: jul21, end: aug21, asConsumed: true})
	}
	stripe := []string{"cust_1|2026-06:0/0/0,2026-07:11/0/0,2026-08:20/0/0,2026-09:0/0/0"}

	t.Run("simple invoice: 11 in July, 20 in August", func(t *testing.T) {
		e := stack()
		e.invoice("inv_1", "sli_1", 31, jul14, jul21, aug21, nil)
		e.recognize(utc(time.October, 1).Add(2 * time.Hour))
		require.Equal(t, stripe, report(e))
	})

	t.Run("revenue excludes inclusive tax: 35 with 4 tax is 31", func(t *testing.T) {
		e := stack()
		require.NoError(t, e.taxes.Create(e.ctx, &taxapplied.TaxApplied{ID: "ta_1", EntityType: types.TaxRateEntityTypeInvoice, EntityID: "inv_1",
			TaxBehavior: types.TaxBehaviorInclusive, TaxAmount: decimal.NewFromInt(4), BaseModel: types.GetDefaultBaseModel(e.ctx)}))
		e.invoice("inv_1", "sli_1", 35, jul14, jul21, aug21, func(inv *invoice.Invoice) { inv.TotalTax = decimal.NewFromInt(4) })
		e.recognize(utc(time.October, 1).Add(2 * time.Hour))
		require.Equal(t, stripe, report(e))
	})

	t.Run("the amount due is not revenue: 10 paid from customer balance is still 31", func(t *testing.T) {
		e := stack()
		e.invoice("inv_1", "sli_1", 31, jul14, jul21, aug21, func(inv *invoice.Invoice) {
			inv.TotalPrepaidCreditsApplied, inv.Total = decimal.NewFromInt(10), decimal.NewFromInt(21)
		})
		e.recognize(utc(time.October, 1).Add(2 * time.Hour))
		require.Equal(t, stripe, report(e))
	})

	t.Run("voided Sep 12: without period close, July and August are restated to 0", func(t *testing.T) {
		// Stripe closes periods, so it shows 11, 20 and −31 in September; with close (8.28) the corrections would land
		// in the first open month the same way.
		e := stack()
		inv := e.invoice("inv_1", "sli_1", 31, jul14, jul21, aug21, nil)
		e.recognize(utc(time.September, 1).Add(2 * time.Hour))
		require.Equal(t, stripe, report(e))

		inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(utc(time.September, 12))
		require.NoError(t, e.invoices.Update(e.ctx, inv))
		require.NoError(t, e.accounting.HandleEvents(e.ctx, accountingsvc.HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)}))
		e.recognize(utc(time.October, 1).Add(2 * time.Hour))
		require.Equal(t, []string{}, report(e))

		resp, err := e.reports.GetRollforward(e.ctx, &dto.RollforwardRequest{PeriodStart: "2026-09", Currency: "usd",
			Accounts: []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue, types.LedgerAccountUnbilledReceivable, types.LedgerAccountRevenue}})
		require.NoError(t, err)
		require.True(t, lo.EveryBy(resp.Totals, func(r *dto.RollforwardRow) bool { return r.Closing.IsZero() }), "every balance nets to zero")
	})
}

func TestWaterfall_ContractAndStandalone(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_wf")
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	prevMonth := thisMonth.AddDate(0, -1, 0)
	nextMonth := thisMonth.AddDate(0, 1, 0)
	afterNext := nextMonth.AddDate(0, 1, 0)

	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	contracts := testutil.NewInMemoryContractStore()
	pobStore := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()
	invoices := testutil.NewInMemoryInvoiceStore()
	taxes := testutil.NewInMemoryTaxAppliedStore()
	prices := testutil.NewInMemoryPriceStore()
	settingsStore := testutil.NewInMemorySettingsStore()

	base := types.GetDefaultBaseModel(ctx)
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_contract", Timezone: "UTC", BaseModel: base}))
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_standalone", Timezone: "UTC", BaseModel: base}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_contract", SubscriptionStatus: types.SubscriptionStatusActive, Timezone: "UTC", BaseModel: base}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_standalone", SubscriptionStatus: types.SubscriptionStatusActive, Timezone: "UTC", BaseModel: base}))

	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_contract").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_contract").WithStatus(types.StatusPublished).Build()))
	require.NoError(t, pobStore.Create(ctx, domainPOB.NewBuilder(nil).WithID("pob_1").WithContractID(c.ID()).WithProductID("prod_1").
		WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationPeriodEvenProrated).
		WithAllocatedAmount(decimal.NewFromInt(300)).WithServiceStart(prevMonth).WithServiceEnd(lo.ToPtr(afterNext)).
		WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()))

	standaloneInv := &invoice.Invoice{
		ID: "inv_standalone", CustomerID: "cust_standalone", SubscriptionID: lo.ToPtr("subs_standalone"),
		InvoiceType: types.InvoiceTypeSubscription, InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd",
		Subtotal: decimal.NewFromInt(300), Total: decimal.NewFromInt(300), FinalizedAt: lo.ToPtr(prevMonth),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: base,
		LineItems: []*invoice.InvoiceLineItem{{
			ID: "li_standalone", SubscriptionLineItemID: lo.ToPtr("sli_standalone"), Amount: decimal.NewFromInt(300),
			PeriodStart: lo.ToPtr(prevMonth), PeriodEnd: lo.ToPtr(afterNext),
			EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: base,
		}},
	}
	require.NoError(t, invoices.CreateWithLineItems(ctx, standaloneInv))

	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	journal := journalsvc.NewJournalService(store, periods)
	pobService := pobsvc.NewPerformanceObligationService(pobStore, contracts, subs, invoices, testutil.NewInMemoryCreditNoteStore(), taxes, prices, settingsStore, journal)
	iRec := revrecsvc.NewInvoiceRecognizer(invoices, testutil.NewInMemoryCreditNoteStore(), taxes, contracts, journal, periods, subs, customers)
	recService := revrecsvc.NewRevenueRecognitionService(testutil.NewMockPostgresClient(nil), journal, contractsvc.NewContractService(contracts), pobService, periods,
		contracts, invoices, testutil.NewInMemoryCreditNoteStore(), taxes, subs, customers, settingsStore, nil, nil)
	accounting := accountingsvc.NewAccountingService(testutil.NewMockPostgresClient(nil), journal,
		billingsvc.NewBillingAccountingService(invoices, testutil.NewInMemoryCreditNoteStore(), testutil.NewInMemoryPaymentStore(), testutil.NewInMemoryRefundStore(), taxes, subs, customers, contracts, pobService), recService)

	// Recognize prevMonth for both contract and standalone invoice so prevMonth is actual.
	require.NoError(t, accounting.HandleEvents(ctx, accountingsvc.HandleEventsRequest{Events: billingsvc.InvoiceEvents(standaloneInv)}))
	require.NoError(t, recService.RunRecognition(ctx, revrecsvc.RecognitionRunRequest{Scope: domainJournal.Scope{ContractID: c.ID()}, AsOf: thisMonth.Add(time.Hour)}))
	invEntries, err := iRec.Recognize(ctx, standaloneInv.ID, thisMonth.Add(time.Hour), revrecsvc.RecognizeOptions{})
	require.NoError(t, err)
	err = journal.Post(ctx, testutil.NoJournalEntries, invEntries)
	require.NoError(t, err)

	reports := NewRevenueReportService(journal, recService, contracts, subs, invoices, nil, nil)
	resp, err := reports.GetWaterfall(ctx, &dto.WaterfallRequest{
		PeriodStart: prevMonth.Format(periodLayout),
		PeriodEnd:   nextMonth.Format(periodLayout),
		Currency:    "usd",
		GroupBy:     types.RevenueReportGroupByCustomer,
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 2)

	byCustomer := lo.KeyBy(resp.Items, func(r *dto.WaterfallRow) string { return lo.FromPtr(r.CustomerID) })
	for _, custID := range []string{"cust_contract", "cust_standalone"} {
		row := byCustomer[custID]
		require.NotNil(t, row, "missing waterfall row for %s", custID)
		require.Len(t, row.Cells, 3)
		// prevMonth: actual 100
		require.Equal(t, "100", row.Cells[0].Revenue.Actual.String(), "%s prevMonth actual", custID)
		require.True(t, row.Cells[0].Revenue.Pending.IsZero(), "%s prevMonth pending", custID)
		// thisMonth: pending + scheduled = 100
		require.Equal(t, "100", row.Cells[1].Revenue.Pending.Add(row.Cells[1].Revenue.Scheduled).String(), "%s thisMonth pending+scheduled", custID)
		// nextMonth: scheduled 100
		require.Equal(t, "100", row.Cells[2].Revenue.Scheduled.String(), "%s nextMonth scheduled", custID)
	}
}

func TestReportsRespectEntryStatus(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar15 := time.Date(2026, 3, 15, 2, 0, 0, 0, time.UTC)

	env := newE2EStack(t, e2ePOB{id: "pob_1", sli: "sli_1", method: types.AmortizationPeriodEven, start: jan1, end: jan1.AddDate(1, 0, 0), allocated: 1200})
	env.invoice("inv_1", "sli_1", 1200, jan1, jan1, jan1.AddDate(1, 0, 0), nil)

	// Recognize Jan, then the Mar 15 daily run posts Feb and saves Mar to date as a preview.
	env.recognize(feb1.Add(2 * time.Hour))
	env.dailyRun(mar15)

	// Rollforward for Jan-Mar includes Jan (100) and Feb (100), and excludes the saved Mar preview.
	rf, err := env.reports.GetRollforward(env.ctx, &dto.RollforwardRequest{
		PeriodStart: "2026-01",
		PeriodEnd:   "2026-03",
		Currency:    "usd",
		Accounts:    []types.LedgerAccountKey{types.LedgerAccountRevenue},
	})
	require.NoError(t, err)
	byPeriod := lo.KeyBy(rf.Totals, func(r *dto.RollforwardRow) string { return r.Period })
	require.Equal(t, "100", byPeriod["2026-01"].Closing.String())
	require.Equal(t, "200", byPeriod["2026-02"].Closing.String())
	require.Equal(t, "200", byPeriod["2026-03"].Closing.String(), "preview entry must not leak into rollforward")

	// Waterfall on Mar 15: Jan & Feb actual, Mar pending (from preview, not actual!) + scheduled, Apr scheduled.
	wf, err := env.reports.GetWaterfall(env.ctx, &dto.WaterfallRequest{
		PeriodStart: "2026-01",
		PeriodEnd:   "2026-04",
		Currency:    "usd",
		AsOf:        lo.ToPtr(mar15),
	})
	require.NoError(t, err)
	require.Len(t, wf.Totals, 4)
	require.Equal(t, "100", wf.Totals[0].Revenue.Actual.String())
	require.Equal(t, "100", wf.Totals[1].Revenue.Actual.String())
	require.True(t, wf.Totals[2].Revenue.Actual.IsZero(), "Mar preview must not be counted as actual")
	require.True(t, wf.Totals[2].Revenue.Pending.IsPositive(), "Mar preview appears in pending")
	require.Equal(t, "100", wf.Totals[2].Revenue.Pending.Add(wf.Totals[2].Revenue.Scheduled).String(), "Mar pending+scheduled equals full month without double-counting")
	require.Equal(t, "100", wf.Totals[3].Revenue.Scheduled.String())
}

// fakePreviews answers GetPreviewInvoice with a total of total, and records how many earlier previews its last call got.
type fakePreviews struct {
	service.InvoiceService
	total   int64
	calls   int
	earlier int
}

func (f *fakePreviews) GetPreviewInvoice(_ context.Context, req dto.GetPreviewInvoiceRequest) (*dto.InvoiceResponse, error) {
	f.calls++
	f.earlier = len(req.EarlierPreviews)
	return &dto.InvoiceResponse{Invoice: invoice.Invoice{Currency: "usd", Total: decimal.NewFromInt(f.total)}}, nil
}

// TestGetInvoicingSchedule runs one monthly subscription per case, started two months ago, over a range from two months
// ago to three months ahead. Cells read period:invoiced/void/upcoming, m(k) being the 1st of the month k months from now.
func TestGetInvoicingSchedule(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_schedule")
	base := types.GetDefaultBaseModel(ctx)
	env := types.GetEnvironmentID(ctx)
	now := time.Now()

	m := func(loc *time.Location, k int) time.Time {
		n := now.In(loc)
		return time.Date(n.Year(), n.Month()+time.Month(k), 1, 0, 0, 0, 0, loc)
	}
	// cycle is the invoice for month k-1, created at its end, m(k); the activation invoice is issued at m(-2).
	cycle := func(loc *time.Location, id string, status types.InvoiceStatus, k int, total int64) *invoice.Invoice {
		return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_1"), InvoiceType: types.InvoiceTypeSubscription,
			InvoiceStatus: status, BillingReason: string(types.InvoiceBillingReasonSubscriptionCycle), Currency: "usd", Total: decimal.NewFromInt(total),
			PeriodStart: lo.ToPtr(m(loc, k-1)), PeriodEnd: lo.ToPtr(m(loc, k)), IssueDate: lo.ToPtr(m(loc, k)), FinalizedAt: lo.ToPtr(m(loc, k)),
			EnvironmentID: env, BaseModel: base}
	}
	activation := func(loc *time.Location) *invoice.Invoice {
		inv := cycle(loc, "inv_create", types.InvoiceStatusFinalized, -1, 100)
		inv.BillingReason, inv.IssueDate, inv.FinalizedAt = string(types.InvoiceBillingReasonSubscriptionCreate), lo.ToPtr(m(loc, -2)), lo.ToPtr(now)
		return inv
	}

	tests := []struct {
		name       string
		loc        string // the subscription's timezone; UTC when empty
		byContract bool
		subEnd     func(loc *time.Location) *time.Time
		invoices   func(loc *time.Location) []*invoice.Invoice
		preview    int64
		want       []string
	}{
		{
			name:       "invoices count on their issue date even when finalized today; periods not invoiced come from the preview",
			byContract: true,
			invoices: func(loc *time.Location) []*invoice.Invoice {
				return []*invoice.Invoice{activation(loc), cycle(loc, "inv_1", types.InvoiceStatusFinalized, -1, 100), cycle(loc, "inv_2", types.InvoiceStatusFinalized, 0, 118)}
			},
			preview: 118,
			want:    []string{"m-2:100/0/0", "m-1:100/0/0", "m0:118/0/0", "m1:0/0/118", "m2:0/0/118", "m3:0/0/118"},
		},
		{
			name: "Asia/Kolkata: invoices and previews land in local months",
			loc:  "Asia/Kolkata",
			invoices: func(loc *time.Location) []*invoice.Invoice {
				return []*invoice.Invoice{cycle(loc, "inv_1", types.InvoiceStatusFinalized, -1, 50)}
			},
			preview: 50,
			want:    []string{"m-2:0/0/0", "m-1:50/0/0", "m0:0/0/50", "m1:0/0/50", "m2:0/0/50", "m3:0/0/50"},
		},
		{
			name:   "subscription ending mid-range previews nothing after its end",
			subEnd: func(loc *time.Location) *time.Time { return lo.ToPtr(m(loc, 2)) },
			invoices: func(loc *time.Location) []*invoice.Invoice {
				return []*invoice.Invoice{activation(loc), cycle(loc, "inv_1", types.InvoiceStatusFinalized, -1, 100), cycle(loc, "inv_2", types.InvoiceStatusFinalized, 0, 100)}
			},
			preview: 100,
			want:    []string{"m-2:100/0/0", "m-1:100/0/0", "m0:100/0/0", "m1:0/0/100", "m2:0/0/100", "m3:0/0/0"},
		},
		{
			name: "voided is void and a draft upcoming at its own total; neither, nor a skipped period, is previewed again",
			invoices: func(loc *time.Location) []*invoice.Invoice {
				return []*invoice.Invoice{activation(loc), cycle(loc, "inv_1", types.InvoiceStatusVoided, -1, 100), cycle(loc, "inv_2", types.InvoiceStatusFinalized, 0, 100),
					cycle(loc, "inv_3", types.InvoiceStatusDraft, 1, 70), cycle(loc, "inv_4", types.InvoiceStatusSkipped, 2, 0)}
			},
			preview: 100,
			want:    []string{"m-2:100/0/0", "m-1:0/100/0", "m0:100/0/0", "m1:0/0/70", "m2:0/0/0", "m3:0/0/100"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(lo.CoalesceOrEmpty(tt.loc, "UTC"))
			require.NoError(t, err)

			contracts := testutil.NewInMemoryContractStore()
			subs := testutil.NewInMemorySubscriptionStore()
			invoices := testutil.NewInMemoryInvoiceStore()
			var subEnd *time.Time
			if tt.subEnd != nil {
				subEnd = tt.subEnd(loc)
			}
			require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_1", CustomerID: "cust_1", Currency: "usd",
				Timezone: loc.String(), BillingAnchor: m(loc, -2), StartDate: m(loc, -2), EndDate: subEnd, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1, SubscriptionStatus: types.SubscriptionStatusActive, EnvironmentID: env, BaseModel: base}))
			for _, i := range tt.invoices(loc) {
				require.NoError(t, invoices.CreateWithLineItems(ctx, i))
			}

			req := &dto.InvoicingScheduleRequest{PeriodStart: m(loc, -2).Format("2006-01"), PeriodEnd: m(loc, 3).Format("2006-01"), Currency: "USD",
				SubscriptionIDs: []string{"subs_1"}}
			if tt.byContract {
				require.NoError(t, contracts.CreateWithAssociation(ctx,
					domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").
						WithCurrency("usd").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build(),
					domainContract.NewAssociationBuilder(nil).WithID("assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_1").
						WithStatus(types.StatusPublished).Build()))
				req.SubscriptionIDs, req.ContractIDs = nil, []string{"contract_1"}
			}

			previews := &fakePreviews{total: tt.preview}
			resp, err := NewRevenueReportService(nil, nil, contracts, subs, invoices, previews, nil).GetInvoicingSchedule(ctx, req)
			require.NoError(t, err)
			require.Equal(t, max(previews.calls-1, 0), previews.earlier, "every preview gets the earlier ones")
			labels := map[string]string{}
			for k := -2; k <= 3; k++ {
				labels[m(loc, k).Format("2006-01")] = fmt.Sprintf("m%d", k)
			}
			require.Equal(t, tt.want, lo.Map(resp.Months, func(c *dto.InvoicingScheduleMonth, _ int) string {
				return labels[c.Period] + ":" + c.Invoiced.String() + "/" + c.Void.String() + "/" + c.Upcoming.String()
			}))
		})
	}

	t.Run("contract_ids or subscription_ids is required", func(t *testing.T) {
		_, err := NewRevenueReportService(nil, nil, nil, nil, nil, nil, nil).GetInvoicingSchedule(ctx, &dto.InvoicingScheduleRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02", Currency: "usd"})
		require.True(t, ierr.IsValidation(err))
	})
}

// Without a currency, the reports use the one with the most entries and list every currency.
func TestReportsDefaultCurrency(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	svc, _, _, _ := newTestService(ctx, t)

	waterfall, err := svc.GetWaterfall(ctx, &dto.WaterfallRequest{PeriodStart: "2026-01", PeriodEnd: "2026-02"})
	require.NoError(t, err)
	require.Equal(t, "usd", waterfall.Currency)
	require.Equal(t, []string{"usd"}, waterfall.Currencies)
	require.Equal(t, "230", waterfall.Totals[0].Revenue.Actual.String())

	rollforward, err := svc.GetRollforward(ctx, &dto.RollforwardRequest{PeriodStart: "2026-02"})
	require.NoError(t, err)
	require.Equal(t, "usd", rollforward.Currency)
	require.Equal(t, []string{"usd"}, rollforward.Currencies)
}
