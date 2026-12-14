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
	var classifiedAt *time.Time
	if l.classified {
		classifiedAt = &l.createdAt
	}
	_, err := f.client.Writer(ctx).ExecContext(ctx,
		`INSERT INTO bank_transactions (id, tenant_id, environment_id, status, created_at, updated_at, idempotency_key, amount, currency,
		   value_date, reconciliation_status, file_sha256, file_name, classified_at, customer_id)
		 VALUES ($1,$2,$3,'published',$4,$4,$5,10,$6,$4,$7,$8,$9,$10,$11)`,
		l.id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), l.createdAt, "key_"+l.id, l.currency, l.state, l.file, l.name,
		classifiedAt, l.customerID)
	require.NoError(t, err)
}

// CreateBulk saves more lines than one insert can bind, in batches of one transaction, scoped to the tenant and
// environment in ctx: a duplicate in the last batch saves none of them. An archived line cannot be updated.
func TestBankTransactionCreateBulkBatches(t *testing.T) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM bank_transactions WHERE tenant_id = $1", types.GetTenantID(f.ctx))
		require.NoError(t, err)
	})
	repo := entrepo.NewBankTransactionRepository(f.client, logger.NewNoopLogger())
	lines := make([]*domainBankTransaction.BankTransaction, 2500)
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
		_, total, err := repo.ListPage(f.ctx, &types.TransactionFilter{QueryFilter: types.NewDefaultQueryFilter()})
		require.NoError(t, err)
		return total
	}

	duplicate := *lines[0]
	duplicate.ID = "btxn_bulk_dup_" + f.run
	err := repo.CreateBulk(f.ctx, append(lines[:len(lines):len(lines)], &duplicate))
	require.True(t, ierr.IsAlreadyExists(err), "err: %v", err)
	require.Zero(t, count(), "a duplicate in the last batch rolls back the earlier batches")

	require.NoError(t, repo.CreateBulk(f.ctx, lines))
	require.Equal(t, len(lines), count())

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
		// The fixture writes no source column, as rows written before it existed: they read back as statement_upload.
		require.Equal(t, types.BankTransactionSourceStatementUpload, lines[0].Source, name)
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
	require.Equal(t, 1, usd.Confirmed.Count)
	require.Equal(t, 2, usd.Pending.Count)
	require.Equal(t, 3, usd.CustomerPayments.Count)
	require.Nil(t, summary.AutoMatch["eur"], "file B is filtered out")
	require.Equal(t, []string{"usd"}, summary.AvailableCurrencies, "the file filter still applies; only currency is dropped")
	require.True(t, summary.UnmatchedCash["usd"].Equal(decimal.NewFromInt(20)), "the two pending usd lines of file A")
	require.True(t, summary.MatchedInRange["usd"].Equal(decimal.NewFromInt(10)))

	progress, err := repo.ImportProgress(f.ctx, fileA)
	require.NoError(t, err)
	require.Equal(t, "first.csv", progress.FileName)
	require.Equal(t, 3, progress.Total)
	require.Equal(t, 3, progress.Matched, "the confirmed line and the two classified pending ones")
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
		VALUES ($1,$2,$3,'published',now(),now(),$4,'srch','srch.csv',5000000,'inr',now(),'PENDING','NEFT CR',$5,$6::jsonb),
		       ($7,$2,$3,'published',now(),now(),$8,'srch','srch.csv',123,'inr',now(),'PENDING','NEFT CR',$9,NULL),
		       ($10,$2,$3,'published',now(),now(),$11,'srch','srch.csv',50685.60,'inr',now(),'PENDING','IMPS CR',NULL,NULL),
		       ($12,$2,$3,'published',now(),now(),$13,'srch','srch.csv',7,'inr',now(),'CONFIRMED','RTGS CR',NULL,'{"lines":null,"written_off_amount":"7"}'::jsonb)`,
		lineID, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx), "key_"+lineID, customerID,
		`{"lines":[{"invoice_id":"inv_srch_`+f.run+`","amount":"5000000"}],"written_off_amount":"0"}`,
		hiddenLine, "key_"+hiddenLine, hiddenID, "btxn_srch_paise_"+f.run, "key_btxn_srch_paise_"+f.run,
		"btxn_srch_writeoff_"+f.run, "key_btxn_srch_writeoff_"+f.run)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		q    string
		want int
	}{
		"customer name":              {q: "squirrelly", want: 1},
		"split invoice number":       {q: "test-sq-" + f.run, want: 1}, // past a written-off split stored with "lines": null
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
		customers, err := customerRepo.List(f.ctx, &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), Filters: containsFilter("name", tc.q)})
		require.NoError(t, err, name)
		invoices, err := invoiceRepo.List(f.ctx, &types.InvoiceFilter{QueryFilter: types.NewDefaultQueryFilter(), Filters: containsFilter("invoice_number", tc.q), SkipLineItems: true})
		require.NoError(t, err, name)
		filter := &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Q: tc.q}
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

// containsFilter is the generic filter for a field containing value, ignoring case.
func containsFilter(field, value string) []*types.FilterCondition {
	return []*types.FilterCondition{{
		Field:    lo.ToPtr(field),
		Operator: lo.ToPtr(types.CONTAINS),
		DataType: lo.ToPtr(types.DataTypeString),
		Value:    &types.Value{String: lo.ToPtr(value)},
	}}
}
