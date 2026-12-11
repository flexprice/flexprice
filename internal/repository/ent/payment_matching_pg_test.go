//go:build pgintegration

package ent_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	domainBankTransaction "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// bankLineSpec is one bank_transactions row written straight to the table.
type bankLineSpec struct {
	id, file, name, currency, state, evidence string
	customerID                                *string
	createdAt                                 time.Time
	classified                                bool
}

func insertBankLine(t *testing.T, f *reminderFixture, ctx context.Context, l bankLineSpec) {
	t.Helper()
	var classifiedAt *time.Time
	if l.classified {
		classifiedAt = &l.createdAt
	}
	_, err := f.client.Writer(ctx).ExecContext(ctx,
		`INSERT INTO bank_transactions (id, tenant_id, environment_id, status, created_at, updated_at, fingerprint, amount, currency,
		   value_date, reconciliation_status, file_sha256, file_name, classified_at, customer_id, match_evidence)
		 VALUES ($1,$2,$3,'published',$4,$4,$5,10,$6,$4,$7,$8,$9,$10,$11,$12::jsonb)`,
		l.id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), l.createdAt, "fp_"+l.id, l.currency, l.state, l.file, l.name,
		classifiedAt, l.customerID, lo.CoalesceOrEmpty(l.evidence, "{}"))
	require.NoError(t, err)
}

// The statement-file list groups by file with its first name, the file filter keeps only those files' lines, and the
// summary's auto-match columns and the progress's retryable count read the stored evidence.
func TestBankTransactionRepositoryStatementFiles(t *testing.T) {
	f := newReminderFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(f.ctx), types.GetTenantID(f.other)}))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	fileA, fileB := "a_"+f.run, "b_"+f.run
	early, late := f.asOf.Add(-2*time.Hour), f.asOf.Add(-time.Hour)
	for _, l := range []bankLineSpec{
		{id: "btxn_a1_" + f.run, file: fileA, name: "first.csv", currency: "usd", state: "CONFIRMED", createdAt: early, classified: true, evidence: `{"auto_applied": true}`},
		{id: "btxn_a2_" + f.run, file: fileA, name: "renamed.csv", currency: "usd", state: "PENDING", createdAt: early.Add(time.Minute), classified: true, evidence: `{"ai_status": "FAILED"}`},
		{id: "btxn_a3_" + f.run, file: fileA, name: "renamed.csv", currency: "usd", state: "PENDING", createdAt: early.Add(time.Minute), classified: true, evidence: `{"ai_status": "TIMED_OUT"}`, customerID: lo.ToPtr("cust_chosen")},
		{id: "btxn_b1_" + f.run, file: fileB, name: "second.csv", currency: "usd", state: "PENDING", createdAt: late},
		{id: "btxn_b2_" + f.run, file: fileB, name: "second.csv", currency: "eur", state: "PENDING", createdAt: late},
	} {
		insertBankLine(t, f, f.ctx, l)
	}
	insertBankLine(t, f, f.other, bankLineSpec{id: "btxn_other_" + f.run, file: fileA, name: "other.csv", currency: "usd", state: "PENDING", createdAt: late})

	files, total, err := repo.ListImports(f.ctx, types.NewDefaultQueryFilter())
	require.NoError(t, err)
	require.Equal(t, 2, total, "another tenant's line of the same file is not counted")
	require.Len(t, files, 2)
	require.Equal(t, fileB, files[0].ContentSHA256, "newest import first")
	require.Equal(t, []string{"eur", "usd"}, files[0].Currencies)
	require.Equal(t, 2, files[0].Pending)
	require.Equal(t, fileA, files[1].ContentSHA256)
	require.Equal(t, "first.csv", files[1].FileName, "the name at first import")
	require.Equal(t, 3, files[1].Lines)
	require.Equal(t, 2, files[1].Pending)

	page, total, err := repo.ListImports(f.ctx, &types.QueryFilter{Limit: lo.ToPtr(1), Offset: lo.ToPtr(1)})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, fileA, page[0].ContentSHA256)

	for name, tc := range map[string]struct {
		files []string
		want  int
	}{"one file": {[]string{fileA}, 3}, "two files": {[]string{fileA, fileB}, 5}} {
		lines, total, err := repo.ListPage(f.ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: tc.files})
		require.NoError(t, err, name)
		require.Equal(t, tc.want, total, name)
		require.Len(t, lines, tc.want, name)
	}

	// A line of a file still being classified, with no classification yet, waits outside needs review.
	processing := &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: types.PaymentViewNeedsReview, ProcessingFiles: []string{fileB}}
	review, total, err := repo.ListPage(f.ctx, processing)
	require.NoError(t, err)
	require.Equal(t, 2, total, "file A's two pending lines; file B's unclassified lines are still processing")
	require.ElementsMatch(t, []string{"btxn_a2_" + f.run, "btxn_a3_" + f.run}, lo.Map(review, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID }))
	processingSummary, err := repo.Summary(f.ctx, processing)
	require.NoError(t, err)
	require.Equal(t, 2, processingSummary.Counts[types.PaymentViewNeedsReview], "the summary agrees with the list")
	require.Equal(t, 5, processingSummary.Counts[types.PaymentViewAll], "the view is not applied to the summary")

	chosen, total, err := repo.ListPage(f.ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), CustomerID: "cust_chosen"})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, "btxn_a3_"+f.run, chosen[0].ID)

	oldest, _, err := repo.ListPage(f.ctx, &types.TransactionFilter{QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(1), Sort: lo.ToPtr("received_at"), Order: lo.ToPtr("asc")}})
	require.NoError(t, err)
	require.Equal(t, "btxn_a1_"+f.run, oldest[0].ID, "sorted oldest first, the id breaking ties")

	summary, err := repo.Summary(f.ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: []string{fileA}})
	require.NoError(t, err)
	require.Equal(t, 3, summary.Counts[types.PaymentViewAll])
	require.Equal(t, 2, summary.Counts[types.PaymentViewNeedsReview])
	require.Equal(t, 1, summary.Counts[types.PaymentViewMatched])
	usd := summary.AutoMatch["usd"]
	require.NotNil(t, usd)
	require.Equal(t, 1, usd.AutoApplied.Count)
	require.Equal(t, 0, usd.ConfirmedByPerson.Count)
	require.Equal(t, 2, usd.Pending.Count)
	require.Equal(t, 3, usd.CustomerPayments.Count)
	require.Nil(t, summary.AutoMatch["eur"], "file B is filtered out")
	require.Equal(t, []string{"usd"}, summary.AvailableCurrencies, "the file filter still applies; only currency is dropped")
	require.True(t, summary.UnmatchedCash["usd"].Equal(decimal.NewFromInt(20)), "the two pending usd lines of file A")
	require.True(t, summary.MatchedInRange["usd"].Equal(decimal.NewFromInt(10)))

	progress, err := repo.ImportProgress(f.ctx, fileA)
	require.NoError(t, err)
	require.Equal(t, "first.csv", progress.FileName)
	require.Equal(t, 1, progress.AIRetryable, "the failed line; not the timed-out one a person chose a customer for")
}

// The invoice list's currency filter ignores case, and the customer name-prefix filter matches ignoring case with LIKE
// wildcards in a prefix taken literally.
func TestInvoiceCurrencyAndCustomerNamePrefixFilters(t *testing.T) {
	f := newReminderFixture(t)
	log := logger.NewNoopLogger()
	customerID := "cust_cur_" + f.run
	f.insertCustomer(t, f.ctx, customerSpec{id: customerID, name: "Ancile Co", email: "ancile@example.com"})
	f.insertInvoice(t, f.ctx, invSpec{id: "inv_cur_open_" + f.run, customer: customerID, currency: "usd", invoiceStatus: "FINALIZED",
		paymentStatus: string(types.PaymentStatusPending), number: "CUR-1-" + f.run, total: 100, remaining: 100})
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, `UPDATE invoices SET subtotal = amount_due, total = amount_due, total_tax = 0,
		total_discount = 0, adjustment_amount = 0, refunded_amount = 0, total_prepaid_credits_applied = 0 WHERE customer_id = $1`, customerID)
	require.NoError(t, err)

	byName := types.NewNoLimitCustomerFilter()
	byName.NamePrefixes = []string{"ANCILE", "no_such%"}
	named, err := entrepo.NewCustomerRepository(f.client, log, cache.NewRedisCache()).List(f.ctx, byName)
	require.NoError(t, err)
	require.Len(t, named, 1)
	require.Equal(t, customerID, named[0].ID)

	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID, filter.Currency, filter.SkipLineItems = customerID, "USD", true
	byCurrency, err := entrepo.NewInvoiceRepository(f.client, log).List(f.ctx, filter)
	require.NoError(t, err)
	require.Len(t, byCurrency, 1)
}

// Search matches a line by its customer's name, an invoice number in its split, its transaction key and its amount
// written with a symbol and grouping commas; a suppressed customer's name finds nothing.
func TestTransactionSearch(t *testing.T) {
	f := newReminderFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	customerRepo := entrepo.NewCustomerRepository(f.client, logger.NewNoopLogger(), cache.NewRedisCache())
	invoiceRepo := entrepo.NewInvoiceRepository(f.client, logger.NewNoopLogger())
	customerID, hiddenID := "cust_srch_"+f.run, "cust_srch_hidden_"+f.run
	f.insertCustomer(t, f.ctx, customerSpec{id: customerID, name: "Squirrelly Tech", email: "s@example.com"})
	f.insertCustomer(t, f.ctx, customerSpec{id: hiddenID, name: "Hidden Works", email: "h@example.com"})
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, `UPDATE customers SET status = 'suppressed' WHERE id = $1`, hiddenID)
	require.NoError(t, err)
	f.insertInvoice(t, f.ctx, invSpec{id: "inv_srch_" + f.run, customer: customerID, currency: "inr", invoiceStatus: "FINALIZED",
		paymentStatus: string(types.PaymentStatusPending), number: "TEST-SQ-" + f.run, total: 5000000, remaining: 5000000})
	// The fixture leaves the invoice's other amounts NULL; the invoice repository reads them as numbers.
	var numeric []string
	rows, err := f.client.Writer(f.ctx).QueryContext(f.ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_name = 'invoices' AND data_type = 'numeric' AND is_nullable = 'YES'`)
	require.NoError(t, err)
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		numeric = append(numeric, column+" = COALESCE("+column+", 0)")
	}
	require.NoError(t, rows.Close())
	_, err = f.client.Writer(f.ctx).ExecContext(f.ctx, "UPDATE invoices SET "+strings.Join(numeric, ", ")+" WHERE id = $1", "inv_srch_"+f.run)
	require.NoError(t, err)

	lineID, hiddenLine := "btxn_srch_"+f.run, "btxn_srch_hidden_"+f.run
	_, err = f.client.Writer(f.ctx).ExecContext(f.ctx, `INSERT INTO bank_transactions (id, tenant_id, environment_id, status, created_at, updated_at,
		fingerprint, amount, currency, value_date, reconciliation_status, narration, transaction_key, suggested_customer_id, suggested_split)
		VALUES ($1,$2,$3,'published',now(),now(),$4,5000000,'inr',now(),'PENDING','NEFT CR',$5,$6,$7::jsonb),
		       ($8,$2,$3,'published',now(),now(),$9,123,'inr',now(),'PENDING','NEFT CR',NULL,$10,NULL),
		       ($11,$2,$3,'published',now(),now(),$12,50685.60,'inr',now(),'PENDING','IMPS CR',NULL,NULL,NULL)`,
		lineID, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx), "fp_"+lineID, "txn:key_"+f.run, customerID,
		`{"lines":[{"invoice_id":"inv_srch_`+f.run+`","amount":"5000000"}],"credit_amount":"0","written_off_amount":"0"}`,
		hiddenLine, "fp_"+hiddenLine, hiddenID, "btxn_srch_paise_"+f.run, "fp_btxn_srch_paise_"+f.run)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		q    string
		keys []string
		want int
	}{
		"customer name":              {q: "squirrelly", want: 1},
		"suggested invoice number":   {q: "test-sq-" + f.run, want: 1},
		"transaction id":             {q: "anything", keys: []string{"txn:key_" + f.run}, want: 1},
		"amount, Indian grouping":    {q: "₹50,00,000", want: 1},
		"amount with a code":         {q: "INR 5000000.00", want: 1},
		"amount, no grouping":        {q: "50,00,000", want: 1},
		"whole rupees find paise":    {q: "50685", want: 1},
		"whole rupees with symbol":   {q: "₹50,685", want: 1},
		"whole rupees with a code":   {q: "INR 50685", want: 1},
		"exact paise":                {q: "50685.60", want: 1},
		"exact paise, one digit":     {q: "50685.6", want: 1},
		"other paise":                {q: "50685.61", want: 0},
		"next whole rupee":           {q: "50686", want: 0},
		"suppressed customer name":   {q: "Hidden Works", want: 0},
		"narration, any case":        {q: "neft cr", want: 2},
		"line id":                    {q: lineID, want: 1},
		"like wildcards are literal": {q: "NEFT%", want: 0},
	} {
		// The service resolves the customers and invoices named like q through their own repositories.
		customers, err := customerRepo.List(f.ctx, &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), NameContains: tc.q})
		require.NoError(t, err, name)
		invoices, err := invoiceRepo.List(f.ctx, &types.InvoiceFilter{QueryFilter: types.NewDefaultQueryFilter(), InvoiceNumberContains: tc.q, SkipLineItems: true})
		require.NoError(t, err, name)
		filter := &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Q: tc.q, SearchTransactionKeys: tc.keys}
		for _, c := range customers {
			filter.SearchCustomerIDs = append(filter.SearchCustomerIDs, c.ID)
		}
		for _, inv := range invoices {
			filter.SearchInvoiceIDs = append(filter.SearchInvoiceIDs, inv.ID)
		}
		_, total, err := repo.ListPage(f.ctx, filter)
		require.NoError(t, err, name)
		require.Equal(t, tc.want, total, name)
	}
}

// Looking up more payer names than Postgres allows bind parameters (65,535) still works: the lookup is chunked.
func TestCustomerAliasFindBeyondTheBindParameterLimit(t *testing.T) {
	f := newReminderFixture(t)
	repo := entrepo.NewCustomerAliasRepository(f.client, logger.NewNoopLogger())
	values := make([]string, 70000)
	for i := range values {
		values[i] = fmt.Sprintf("PAYER %d", i)
	}
	found, err := repo.Find(f.ctx, types.CustomerAliasKindName, values)
	require.NoError(t, err)
	require.Empty(t, found)
}

// CustomerOrUnresolved keeps the lines chosen or suggested for the customer and those with no customer yet.
func TestBankTransactionCustomerOrUnresolvedFilter(t *testing.T) {
	f := newReminderFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	mine, other := "cust_mine_"+f.run, "cust_other_"+f.run
	at := f.asOf.Add(-time.Hour)
	for _, l := range []bankLineSpec{
		{id: "btxn_chosen_" + f.run, currency: "usd", state: "PENDING", customerID: lo.ToPtr(mine), createdAt: at},
		{id: "btxn_suggested_" + f.run, currency: "usd", state: "PENDING", createdAt: at},
		{id: "btxn_unknown_" + f.run, currency: "usd", state: "PENDING", createdAt: at},
		{id: "btxn_theirs_" + f.run, currency: "usd", state: "PENDING", customerID: lo.ToPtr(other), createdAt: at},
		{id: "btxn_theirs_suggested_" + f.run, currency: "usd", state: "PENDING", createdAt: at},
	} {
		insertBankLine(t, f, f.ctx, l)
	}
	for id, customerID := range map[string]string{"btxn_suggested_" + f.run: mine, "btxn_theirs_suggested_" + f.run: other} {
		_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, "UPDATE bank_transactions SET suggested_customer_id = $1 WHERE id = $2", customerID, id)
		require.NoError(t, err)
	}

	filter := &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), CustomerOrUnresolved: mine}
	lines, err := repo.List(f.ctx, filter)
	require.NoError(t, err)
	ids := lo.Map(lines, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID })
	require.ElementsMatch(t, []string{"btxn_chosen_" + f.run, "btxn_suggested_" + f.run, "btxn_unknown_" + f.run}, ids)
}
