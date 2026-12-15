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

	"github.com/flexprice/flexprice/ent/banktransaction"
	"github.com/flexprice/flexprice/internal/cache"
	domainBankTransaction "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// bankLineSpec is one bank_transactions row written straight to the table.
type bankLineSpec struct {
	id, file, name, currency string
	state                    types.BankTransactionStatus
	customerID               *string
	createdAt                time.Time
	classified               bool
}

// pinnedFixture pins every read to the writer, so a read never misses a fixture row a replica has not caught up on.
func pinnedFixture(t *testing.T) *reminderFixture {
	f := newReminderFixture(t)
	f.ctx, f.other, f.otherEnv = types.WithWriterPinning(f.ctx), types.WithWriterPinning(f.other), types.WithWriterPinning(f.otherEnv)
	return f
}

func insertBankLine(t *testing.T, f *reminderFixture, ctx context.Context, l bankLineSpec) {
	t.Helper()
	// A classified line has its classification and its time, as the builder writes them together.
	var classifiedAt *time.Time
	var classification types.MatchClassification
	if l.classified {
		classifiedAt, classification = &l.createdAt, types.MatchClassificationExactMatch
	}
	_, err := f.client.Writer(ctx).ExecContext(ctx,
		`INSERT INTO bank_transactions (id, tenant_id, environment_id, status, created_at, updated_at, idempotency_key, amount, currency,
		   value_date, reconciliation_status, file_sha256, file_name, classified_at, classification, customer_id)
		 VALUES ($1,$2,$3,'published',$4,$4,$5,10,$6,$4,$7,$8,$9,$10,$11,$12)`,
		l.id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), l.createdAt, "key_"+l.id, l.currency, l.state, l.file, l.name,
		classifiedAt, classification, l.customerID)
	require.NoError(t, err)
}

// CreateBulk saves more lines than one insert can bind, in batches of one transaction, scoped to the tenant and
// environment in ctx: a duplicate in the last batch saves none of them. Every column is written and an unset source
// keeps its default. An archived line cannot be updated.
func TestBankTransactionCreateBulkBatches(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	// 3,000 lines of 26 columns bind 78,000 parameters, more than one insert can.
	lines := make([]*domainBankTransaction.BankTransaction, 3000)
	for i := range lines {
		lines[i] = &domainBankTransaction.BankTransaction{
			ID:                   fmt.Sprintf("btxn_bulk_%s_%d", f.run, i),
			IdempotencyKey:       fmt.Sprintf("key_bulk_%s_%d", f.run, i),
			FileSHA256:           "bulk_" + f.run,
			FileName:             "bulk.csv",
			Amount:               decimal.NewFromInt(10),
			Currency:             "usd",
			ValueDate:            f.asOf,
			Source:               types.BankTransactionSourceStatementUpload,
			ReconciliationStatus: types.BankTransactionStatusPending,
			EnvironmentID:        "env_from_the_row",
			BaseModel:            types.GetDefaultBaseModel(f.ctx),
		}
		lines[i].TenantID = "tenant_from_the_row"
	}
	count := func() int {
		total, err := repo.Count(f.ctx, types.NewNoLimitBankTransactionFilter())
		require.NoError(t, err)
		return total
	}

	duplicate := *lines[0]
	duplicate.ID = "btxn_bulk_dup_" + f.run
	err := repo.CreateBulk(f.ctx, append(lines[:len(lines):len(lines)], &duplicate))
	require.True(t, ierr.IsAlreadyExists(err), "err: %v", err)
	require.Zero(t, count(), "a duplicate in the last batch rolls back the earlier batches")

	classifiedAt := f.asOf.Truncate(time.Microsecond)
	split := &types.BankTransactionSplit{Lines: []types.BankTransactionSplitLine{{InvoiceID: "inv_1", Amount: decimal.NewFromInt(10)}}, UnappliedAmount: decimal.Zero}
	lines[1].Source, lines[1].Classification, lines[1].ClassifiedAt = "", types.MatchClassificationExactMatch, &classifiedAt
	lines[1].CustomerID, lines[1].Split, lines[1].ReconciliationReason = lo.ToPtr("cust_1"), split, "reopened"
	suggestions := suggestion.Suggestions{{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{
		{CustomerID: "cust_1", Name: "Acme", Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 100, Reason: "The name matches one customer exactly"}},
	}}}}
	lines[1].Suggestions = suggestions
	require.NoError(t, repo.CreateBulk(f.ctx, lines))
	require.Equal(t, len(lines), count())
	saved, err := repo.Get(f.ctx, lines[1].ID)
	require.NoError(t, err)
	require.Equal(t, types.BankTransactionSourceStatementUpload, saved.Source, "an unset source keeps the default")
	require.Equal(t, types.MatchClassificationExactMatch, saved.Classification)
	require.True(t, classifiedAt.Equal(lo.FromPtr(saved.ClassifiedAt)))
	require.Equal(t, "cust_1", lo.FromPtr(saved.CustomerID))
	require.Equal(t, "reopened", saved.ReconciliationReason)
	require.Len(t, saved.Split.Lines, 1)
	require.Equal(t, "inv_1", saved.Split.Lines[0].InvoiceID)
	nullSplits, err := f.client.Reader(f.ctx).BankTransaction.Query().Where(banktransaction.ID(lines[2].ID), banktransaction.SplitIsNil()).Count(f.ctx)
	require.NoError(t, err)
	require.Equal(t, 1, nullSplits, "an unset split is SQL NULL, not JSON null")
	require.Equal(t, suggestions, saved.Suggestions)
	nullSuggestions := func(id string) int {
		n, err := f.client.Reader(f.ctx).BankTransaction.Query().Where(banktransaction.ID(id), banktransaction.SuggestionsIsNil()).Count(f.ctx)
		require.NoError(t, err)
		return n
	}
	require.Equal(t, 1, nullSuggestions(lines[2].ID), "no suggestions is SQL NULL, not JSON null")
	saved.Suggestions = nil
	require.NoError(t, repo.Update(f.ctx, saved))
	require.Equal(t, 1, nullSuggestions(saved.ID), "an update without suggestions clears them to SQL NULL")

	_, err = f.client.Writer(f.ctx).ExecContext(f.ctx, `UPDATE bank_transactions SET status = 'archived' WHERE id = $1`, lines[0].ID)
	require.NoError(t, err)
	require.True(t, ierr.IsNotFound(repo.Update(f.ctx, lines[0])), "an archived line is not updated")
}

// The statement-file list groups by file with its first name, the file filter keeps only those files' lines, and the
// summary and the progress count the file's lines.
func TestBankTransactionRepositoryStatementFiles(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(f.ctx), types.GetTenantID(f.other)}))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	fileA, fileB := "a_"+f.run, "b_"+f.run
	early, late := f.asOf.Add(-2*time.Hour), f.asOf.Add(-time.Hour)
	for _, l := range []bankLineSpec{
		{id: "btxn_a1_" + f.run, file: fileA, name: "first.csv", currency: "usd", state: types.BankTransactionStatusConfirmed, createdAt: early, classified: true},
		{id: "btxn_a2_" + f.run, file: fileA, name: "renamed.csv", currency: "usd", state: types.BankTransactionStatusPending, createdAt: early.Add(time.Minute), classified: true},
		{id: "btxn_a3_" + f.run, file: fileA, name: "renamed.csv", currency: "usd", state: types.BankTransactionStatusPending, createdAt: early.Add(time.Minute), classified: true, customerID: lo.ToPtr("cust_chosen")},
		{id: "btxn_b1_" + f.run, file: fileB, name: "second.csv", currency: "usd", state: types.BankTransactionStatusPending, createdAt: late},
		{id: "btxn_b2_" + f.run, file: fileB, name: "second.csv", currency: "eur", state: types.BankTransactionStatusPending, createdAt: late},
	} {
		insertBankLine(t, f, f.ctx, l)
	}
	insertBankLine(t, f, f.other, bankLineSpec{id: "btxn_other_" + f.run, file: fileA, name: "other.csv", currency: "usd", state: types.BankTransactionStatusPending, createdAt: late})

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

	files, total, err = repo.ListImports(f.ctx, nil)
	require.NoError(t, err, "no filter reads the default page")
	require.Equal(t, 2, total)
	require.Len(t, files, 2)

	page, total, err := repo.ListImports(f.ctx, &types.QueryFilter{Limit: lo.ToPtr(1), Offset: lo.ToPtr(1)})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, fileA, page[0].ContentSHA256)

	for name, tc := range map[string]struct {
		files []string
		want  int
	}{"one file": {[]string{fileA}, 3}, "two files": {[]string{fileA, fileB}, 5}} {
		lines, total := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: tc.files})
		require.Equal(t, tc.want, total, name)
		require.Len(t, lines, tc.want, name)
		// The fixture writes no source column, as rows written before it existed: they read back as statement_upload.
		require.Equal(t, types.BankTransactionSourceStatementUpload, lines[0].Source, name)
	}

	// Needs review is every pending line, an unclassified one too: the console shows it as still matching.
	needsReview := &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: types.PaymentViewNeedsReview}
	review, total := listAndCount(t, repo, f.ctx, needsReview)
	every, _ := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	pending := lo.FilterMap(every, func(l *domainBankTransaction.BankTransaction, _ int) (string, bool) { return l.ID, l.IsPending() })
	require.Equal(t, len(pending), total)
	require.ElementsMatch(t, pending, lo.Map(review, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID }))
	require.True(t, lo.SomeBy(review, func(l *domainBankTransaction.BankTransaction) bool { return l.ClassifiedAt == nil }), "an unclassified pending line is in needs review")
	reviewSummary, err := repo.Summary(f.ctx, needsReview)
	require.NoError(t, err)
	require.Equal(t, total, reviewSummary.Counts[types.PaymentViewNeedsReview], "the summary agrees with the list")
	require.Equal(t, 5, reviewSummary.Counts[types.PaymentViewAll], "the view is not applied to the summary")

	chosen, total := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), CustomerID: "cust_chosen"})
	require.Equal(t, 1, total)
	require.Equal(t, "btxn_a3_"+f.run, chosen[0].ID)

	oldest, total := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(1), Sort: lo.ToPtr("received_at"), Order: lo.ToPtr("asc")}})
	require.Equal(t, 5, total, "the count ignores the page")
	require.Equal(t, "btxn_a1_"+f.run, oldest[0].ID, "sorted oldest first, the id breaking ties")
	newest, _ := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(1), Sort: lo.ToPtr("created_at")}})
	require.Equal(t, "btxn_b2_"+f.run, newest[0].ID, "any other sort is newest received first, the id breaking ties")

	for file, want := range map[string]int{fileA: 0, fileB: 2} {
		unclassified, err := repo.List(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: []string{file}, Unclassified: true})
		require.NoError(t, err)
		require.Len(t, unclassified, want, "unclassified lines of %s", file)
	}

	summary, err := repo.Summary(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: []string{fileA}})
	require.NoError(t, err)
	require.Equal(t, 3, summary.Counts[types.PaymentViewAll])
	require.Equal(t, 2, summary.Counts[types.PaymentViewNeedsReview])
	require.Equal(t, 1, summary.Counts[types.PaymentViewMatched])
	usd := summary.AutoMatch["usd"]
	require.NotNil(t, usd)
	require.Equal(t, 1, usd.Confirmed.Count)
	require.Equal(t, 2, usd.Pending.Count)
	require.Equal(t, 3, usd.CustomerPayments.Count)
	require.Nil(t, summary.AutoMatch["eur"], "file B is filtered out")
	require.Equal(t, []string{"usd"}, summary.AvailableCurrencies, "the file filter still applies; only currency is dropped")
	require.True(t, summary.UnmatchedCash["usd"].Equal(decimal.NewFromInt(20)), "the two pending usd lines of file A")
	require.True(t, summary.MatchedInRange["usd"].Equal(decimal.NewFromInt(10)))
	all, err := repo.Summary(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Currency: "EUR"})
	require.NoError(t, err)
	require.Equal(t, 1, all.Counts[types.PaymentViewAll])
	require.Equal(t, []string{"eur", "usd"}, all.AvailableCurrencies, "a currency filter still lists every currency")
	unfiltered, err := repo.Summary(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	require.NoError(t, err)
	require.Equal(t, []string{"eur", "usd"}, unfiltered.AvailableCurrencies, "without one, the groups are the currencies")

	progress, err := repo.ImportProgress(f.ctx, fileA)
	require.NoError(t, err)
	require.Equal(t, "first.csv", progress.FileName)
	require.Equal(t, 3, progress.Total)
	require.Equal(t, 3, progress.Classified, "the confirmed line and the two classified pending ones")
	require.Equal(t, map[types.MatchClassification]int{types.MatchClassificationExactMatch: 2}, progress.Classifications, "the pending lines only")
	empty, err := repo.ImportProgress(f.ctx, "no_such_file")
	require.NoError(t, err)
	require.Zero(t, empty.Total)
}

// The matched total is what confirmed lines applied to invoices: 1,100 received against a 1,000 invoice matches 1,000
// and leaves 100 unapplied.
func TestBankTransactionSummaryMatchedLeavesOutUnapplied(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, `INSERT INTO bank_transactions (id, tenant_id, environment_id, status, created_at, updated_at,
		idempotency_key, file_sha256, file_name, amount, currency, value_date, reconciliation_status, split)
		VALUES ($1,$2,$3,'published',now(),now(),$4,'over','over.csv',1100,'inr',now(),'confirmed',$5::jsonb),
		       ($6,$2,$3,'published',now(),now(),$7,'over','over.csv',500,'inr',now(),'confirmed',NULL)`,
		"btxn_over_"+f.run, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx), "key_over_"+f.run,
		`{"lines":[{"invoice_id":"inv_over","amount":"1000"}],"unapplied_amount":"100"}`,
		"btxn_nosplit_"+f.run, "key_nosplit_"+f.run)
	require.NoError(t, err)

	summary, err := repo.Summary(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	require.NoError(t, err)
	require.Equal(t, "1500", summary.MatchedInRange["inr"].String(), "1,000 of the 1,100 line and the whole 500 line with no split")
}

// Search matches a line by its customer's name, an invoice number in its split and its amount written with a symbol and
// grouping commas; a suppressed customer's name finds nothing.
func TestTransactionSearch(t *testing.T) {
	f := pinnedFixture(t)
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
		WHERE table_schema = current_schema() AND table_name = 'invoices' AND data_type = 'numeric' AND is_nullable = 'YES'`)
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
		idempotency_key, file_sha256, file_name, amount, currency, value_date, reconciliation_status, narration, customer_id, split)
		VALUES ($1,$2,$3,'published',now(),now(),$4,'srch','srch.csv',5000000,'inr',now(),'pending','NEFT CR',$5,$6::jsonb),
		       ($7,$2,$3,'published',now(),now(),$8,'srch','srch.csv',123,'inr',now(),'pending','NEFT CR',$9,NULL),
		       ($10,$2,$3,'published',now(),now(),$11,'srch','srch.csv',50685.60,'inr',now(),'pending','IMPS CR',NULL,NULL),
		       ($12,$2,$3,'published',now(),now(),$13,'srch','srch.csv',7,'inr',now(),'confirmed','RTGS CR',NULL,'{"lines":null,"unapplied_amount":"7"}'::jsonb)`,
		lineID, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx), "key_"+lineID, customerID,
		`{"lines":[{"invoice_id":"inv_srch_`+f.run+`","amount":"5000000"}],"unapplied_amount":"0"}`,
		hiddenLine, "key_"+hiddenLine, hiddenID, "btxn_srch_paise_"+f.run, "key_btxn_srch_paise_"+f.run,
		"btxn_srch_writeoff_"+f.run, "key_btxn_srch_writeoff_"+f.run)
	require.NoError(t, err)

	paiseLine := "btxn_srch_paise_" + f.run
	for name, tc := range map[string]struct {
		q    string
		want []string
	}{
		"customer name":              {q: "squirrelly", want: []string{lineID}},
		"split invoice number":       {q: "test-sq-" + f.run, want: []string{lineID}}, // past an unapplied split stored with "lines": null
		"amount, Indian grouping":    {q: "₹50,00,000", want: []string{lineID}},
		"amount with a code":         {q: "INR 5000000.00", want: []string{lineID}},
		"amount, no grouping":        {q: "50,00,000", want: []string{lineID}},
		"whole rupees find paise":    {q: "50685", want: []string{paiseLine}},
		"whole rupees with symbol":   {q: "₹50,685", want: []string{paiseLine}},
		"whole rupees with a code":   {q: "INR 50685", want: []string{paiseLine}},
		"exact paise":                {q: "50685.60", want: []string{paiseLine}},
		"exact paise, one digit":     {q: "50685.6", want: []string{paiseLine}},
		"other paise":                {q: "50685.61", want: []string{}},
		"next whole rupee":           {q: "50686", want: []string{}},
		"suppressed customer name":   {q: "Hidden Works", want: []string{}},
		"narration, any case":        {q: "neft cr", want: []string{lineID, hiddenLine}},
		"line id":                    {q: lineID, want: []string{lineID}},
		"like wildcards are literal": {q: "NEFT%", want: []string{}},
	} {
		// The service resolves the customers and invoices named like q through their own repositories.
		customers, err := customerRepo.List(f.ctx, &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), Filters: containsFilter("name", tc.q)})
		require.NoError(t, err, name)
		invoices, err := invoiceRepo.List(f.ctx, &types.InvoiceFilter{QueryFilter: types.NewDefaultQueryFilter(), Filters: containsFilter("invoice_number", tc.q), SkipLineItems: true})
		require.NoError(t, err, name)
		filter := &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Q: tc.q}
		for _, c := range customers {
			filter.SearchCustomerIDs = append(filter.SearchCustomerIDs, c.ID)
		}
		for _, inv := range invoices {
			filter.SearchInvoiceIDs = append(filter.SearchInvoiceIDs, inv.ID)
		}
		lines, total := listAndCount(t, repo, f.ctx, filter)
		require.ElementsMatch(t, tc.want, lo.Map(lines, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID }), name)
		require.Equal(t, len(tc.want), total, name)
	}
}

// CustomerOrUnresolved keeps the lines of the customer and those with no customer yet.
func TestBankTransactionCustomerOrUnresolvedFilter(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	mine, other := "cust_mine_"+f.run, "cust_other_"+f.run
	at := f.asOf.Add(-time.Hour)
	for _, l := range []bankLineSpec{
		{id: "btxn_chosen_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, customerID: lo.ToPtr(mine), createdAt: at},
		{id: "btxn_unknown_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, createdAt: at},
		{id: "btxn_theirs_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, customerID: lo.ToPtr(other), createdAt: at},
	} {
		insertBankLine(t, f, f.ctx, l)
	}

	filter := &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), CustomerOrUnresolved: mine}
	lines, err := repo.List(f.ctx, filter)
	require.NoError(t, err)
	ids := lo.Map(lines, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID })
	require.ElementsMatch(t, []string{"btxn_chosen_" + f.run, "btxn_unknown_" + f.run}, ids)
}

// LinkedCustomerID keeps the lines a person chose the customer for, and those with no customer chosen whose customer
// suggestion names it.
func TestBankTransactionLinkedCustomerFilter(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	mine, other := "cust_mine_"+f.run, "cust_other_"+f.run
	at := f.asOf.Add(-time.Hour)
	for _, l := range []bankLineSpec{
		{id: "btxn_chosen_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, customerID: lo.ToPtr(mine), createdAt: at},
		{id: "btxn_suggested_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, createdAt: at},
		{id: "btxn_chosen_other_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, customerID: lo.ToPtr(other), createdAt: at},
		{id: "btxn_suggested_other_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, createdAt: at},
		{id: "btxn_none_" + f.run, currency: "usd", state: types.BankTransactionStatusPending, createdAt: at},
	} {
		insertBankLine(t, f, f.ctx, l)
	}
	suggest := func(id, customerID string) {
		sugs := `[{"type":"customer","customer":{"candidates":[{"customer_id":"` + customerID + `","name":"X","evidence":{"source":"rules","confidence":90}}]}},{"type":"invoice","invoice":{"invoices":[],"unapplied_amount":"0","evidence":null}}]`
		_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, "UPDATE bank_transactions SET suggestions = $1::jsonb WHERE id = $2", sugs, id)
		require.NoError(t, err)
	}
	suggest("btxn_suggested_"+f.run, mine)
	suggest("btxn_chosen_other_"+f.run, mine)
	suggest("btxn_suggested_other_"+f.run, other)

	lines, total := listAndCount(t, repo, f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), LinkedCustomerID: mine})
	ids := lo.Map(lines, func(l *domainBankTransaction.BankTransaction, _ int) string { return l.ID })
	require.ElementsMatch(t, []string{"btxn_chosen_" + f.run, "btxn_suggested_" + f.run}, ids, "a person's other choice wins over the suggestion")
	require.Equal(t, 2, total)
}

// listAndCount lists the lines under filter and counts them.
func listAndCount(t *testing.T, repo domainBankTransaction.Repository, ctx context.Context, filter *types.BankTransactionFilter) ([]*domainBankTransaction.BankTransaction, int) {
	t.Helper()
	lines, err := repo.List(ctx, filter)
	require.NoError(t, err)
	total, err := repo.Count(ctx, filter)
	require.NoError(t, err)
	return lines, total
}

// containsFilter is the generic filter for a field containing value, ignoring case.
func containsFilter(field, value string) []*types.FilterCondition {
	return []*types.FilterCondition{{
		Field:    lo.ToPtr(field),
		Operator: lo.ToPtr(types.CONTAINS),
		DataType: lo.ToPtr(types.DataTypeString),
		Value:    &types.Value{String: lo.ToPtr(value)},
	}}
}
