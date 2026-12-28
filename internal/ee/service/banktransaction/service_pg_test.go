//go:build pgintegration

package banktransaction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

// pgFixture is the bank transaction service on Postgres, scoped to a tenant of its own that is deleted afterwards.
type pgFixture struct {
	ctx    context.Context
	params service.ServiceParams
	svc    BankTransactionService
	// run makes ids unique across processes sharing the database; ids are global, not per tenant.
	run string
}

func newPGFixture(t *testing.T) *pgFixture {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagTransactions: {Enabled: true}}
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { _ = client.Close() })

	run := strings.ReplaceAll(types.GenerateUUID(), "-", "")[:12]
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_pg_"+run), "env_pg_"+run), "user_test")
	ctx = types.WithWriterPinning(ctx)
	t.Cleanup(func() {
		for _, table := range []string{"aliases", "payment_attempts", "payments", "bank_transactions", "invoices", "customers"} {
			_, err := client.Writer(context.Background()).ExecContext(context.Background(),
				"DELETE FROM "+table+" WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(ctx)}))
			require.NoError(t, err)
		}
	})

	mem, redis := cache.NewInMemoryCache(), cache.NewRedisCache()
	params := service.ServiceParams{
		Logger: log, Config: cfg, DB: client,
		CustomerRepo: entrepo.NewCustomerRepository(client, log, redis), InvoiceRepo: entrepo.NewInvoiceRepository(client, log),
		PaymentRepo: entrepo.NewPaymentRepository(client, log), BankTransactionRepo: entrepo.NewBankTransactionRepository(client, log),
		AliasRepo: entrepo.NewAliasRepository(client, log), SubRepo: entrepo.NewSubscriptionRepository(client, log, redis),
		PlanRepo: entrepo.NewPlanRepository(client, log, mem), PriceRepo: entrepo.NewPriceRepository(client, log, redis),
		MeterRepo: entrepo.NewMeterRepository(client, log, mem), EntitlementRepo: entrepo.NewEntitlementRepository(client, log, mem, redis),
		EnvironmentRepo: entrepo.NewEnvironmentRepository(client, log, mem), SettingsRepo: entrepo.NewSettingsRepository(client, log, mem),
		FeatureRepo: entrepo.NewFeatureRepository(client, log, mem, redis), TenantRepo: entrepo.NewTenantRepository(client, log, mem, redis),
		UserRepo: entrepo.NewUserRepository(client, log, redis), AuthRepo: entrepo.NewAuthRepository(client, log),
		WalletRepo: entrepo.NewWalletRepository(client, log, redis), ConnectionRepo: entrepo.NewConnectionRepository(client, log, redis),
		CheckoutSessionRepo:          entrepo.NewCheckoutSessionRepository(client, log),
		EntityIntegrationMappingRepo: entrepo.NewEntityIntegrationMappingRepository(client, log, redis),
		EventPublisher:               testutil.NewInMemoryEventPublisher(testutil.NewInMemoryEventStore()),
		WebhookPublisher:             testutil.NewInMemoryWebhookPublisher(),
	}
	return &pgFixture{ctx: ctx, params: params, svc: NewBankTransactionService(params, nil, nil), run: run}
}

func (f *pgFixture) line(t *testing.T, id string, amount int64) *bankline.BankTransaction {
	t.Helper()
	l := &bankline.BankTransaction{ID: id, IdempotencyKey: "key_" + id, FileSHA256: "sha", FileName: "a.csv",
		Amount: decimal.NewFromInt(amount), Currency: "usd", Source: types.BankTransactionSourceStatementUpload,
		ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: types.GetDefaultBaseModel(f.ctx)}
	require.NoError(t, f.params.BankTransactionRepo.CreateBulk(f.ctx, []*bankline.BankTransaction{l}))
	return l
}

// Two lines paying the same invoice at once wait on its lock: the second sees what the first paid and is refused
// for more than is left, so the invoice is never overpaid.
func TestConfirmPG_LocksTheInvoice(t *testing.T) {
	f := newPGFixture(t)
	base := types.GetDefaultBaseModel(f.ctx)
	require.NoError(t, f.params.CustomerRepo.Create(f.ctx, &customer.Customer{ID: "cust_acme", Name: "Acme", ExternalID: "acme",
		TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base}))
	require.NoError(t, f.params.InvoiceRepo.Create(f.ctx, &invoice.Invoice{ID: "inv_a", CustomerID: "cust_acme", Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base}))
	lines := []*bankline.BankTransaction{f.line(t, "btxn_pg_1", 80), f.line(t, "btxn_pg_2", 80)}

	errs := make([]error, len(lines))
	var wg sync.WaitGroup
	for i, l := range lines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.svc.Confirm(f.ctx, l.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(80)}})
		}()
	}
	wg.Wait()

	refused := lo.Filter(errs, func(err error, _ int) bool { return err != nil })
	require.Len(t, refused, 1, "one confirm wins: %v", errs)
	require.True(t, ierr.IsValidation(refused[0]), "%v", refused[0])

	inv, err := f.params.InvoiceRepo.Get(f.ctx, "inv_a")
	require.NoError(t, err)
	require.True(t, decimal.NewFromInt(20).Equal(inv.AmountRemaining), inv.AmountRemaining.String())
	require.True(t, decimal.NewFromInt(80).Equal(inv.AmountPaid), inv.AmountPaid.String())

	payments, err := f.params.PaymentRepo.List(f.ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), DestinationID: lo.ToPtr("inv_a")})
	require.NoError(t, err)
	require.Len(t, payments, 1, "the refused confirm rolls its payment back")
	require.Equal(t, types.PaymentStatusSucceeded, payments[0].PaymentStatus)
	require.NotNil(t, payments[0].SucceededAt)

	won := lines[lo.IndexOf(errs, nil)]
	got, err := f.params.BankTransactionRepo.Get(f.ctx, won.ID)
	require.NoError(t, err)
	require.Equal(t, types.BankTransactionStatusConfirmed, got.ReconciliationStatus)
	require.Equal(t, won.ID, lo.FromPtr(payments[0].BankTransactionID))
	lost, err := f.params.BankTransactionRepo.Get(f.ctx, lines[1-lo.IndexOf(errs, nil)].ID)
	require.NoError(t, err)
	require.Equal(t, types.BankTransactionStatusPending, lost.ReconciliationStatus)
}

// A statement longer than one lookup batch is found already imported across every batch when read again.
func TestImportStatementPG_AlreadyImportedAcrossBatches(t *testing.T) {
	f := newPGFixture(t)
	rows := importLookupBatch + 500
	csv := func(from, to int) []byte {
		var b strings.Builder
		b.WriteString("Date,Description,Credit,Reference\n")
		for i := from; i < to; i++ {
			fmt.Fprintf(&b, "15/11/2026,ACH CREDIT PAYER %d,%d.00,REF%05d\n", i, i+1, i)
		}
		return []byte(b.String())
	}

	first, err := f.svc.ImportStatement(f.ctx, &bankline.StatementImportRequest{FileName: "a.csv", Data: csv(0, rows), Currency: "usd"})
	require.NoError(t, err)
	require.Len(t, first.LineIDs, rows)

	again, err := f.svc.PreviewImport(f.ctx, &bankline.StatementImportRequest{FileName: "b.csv", Data: csv(0, rows+10), Currency: "usd"})
	require.NoError(t, err)
	require.Equal(t, rows, again.Counts[types.StatementRowStatusAlreadyImported])
	require.Equal(t, 10, again.Counts[types.StatementRowStatusNew])
}

// A search finds every line paying an invoice whose number matches, however many invoices match.
func TestListPG_SearchFindsEveryMatchingInvoice(t *testing.T) {
	f := newPGFixture(t)
	base := types.GetDefaultBaseModel(f.ctx)
	customerID := "cust_bulk_" + f.run
	require.NoError(t, f.params.CustomerRepo.Create(f.ctx, &customer.Customer{ID: customerID, Name: "Bulk", ExternalID: "bulk",
		TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base}))
	const matching = 101
	for i := range matching {
		id := fmt.Sprintf("inv_bulk_%s_%03d", f.run, i)
		require.NoError(t, f.params.InvoiceRepo.Create(f.ctx, &invoice.Invoice{ID: id, CustomerID: customerID, Currency: "usd",
			InvoiceNumber: lo.ToPtr(fmt.Sprintf("BULK-%03d", i)), IdempotencyKey: lo.ToPtr(id), InvoiceType: types.InvoiceTypeOneOff,
			InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
			AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base}))
		l := &bankline.BankTransaction{ID: fmt.Sprintf("btxn_bulk_%s_%03d", f.run, i), IdempotencyKey: fmt.Sprintf("key_bulk_%03d", i),
			FileSHA256: "sha", FileName: "a.csv", Amount: decimal.NewFromInt(100), Currency: "usd",
			Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusConfirmed,
			Split:     bankline.NewSplit([]bankline.Line{{InvoiceID: id, Amount: decimal.NewFromInt(100)}}, decimal.Zero),
			BaseModel: base}
		require.NoError(t, f.params.BankTransactionRepo.CreateBulk(f.ctx, []*bankline.BankTransaction{l}))
	}

	lines, total, err := f.svc.List(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Q: "bulk-"})
	require.NoError(t, err)
	require.Equal(t, matching, total)
	require.Len(t, lines, matching)
	summary, err := f.svc.Summary(f.ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Q: "bulk-"})
	require.NoError(t, err)
	require.Equal(t, matching, summary.Counts[types.PaymentViewAll])
}

// Confirming a line with ids as long as real ones records its payment on Postgres: the payment's idempotency key fits
// its column.
func TestConfirmPG_RealLengthIDs(t *testing.T) {
	f := newPGFixture(t)
	base := types.GetDefaultBaseModel(f.ctx)
	customerID, invoiceID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER), types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE)
	require.NoError(t, f.params.CustomerRepo.Create(f.ctx, &customer.Customer{ID: customerID, Name: "Acme", ExternalID: "acme",
		TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base}))
	require.NoError(t, f.params.InvoiceRepo.Create(f.ctx, &invoice.Invoice{ID: invoiceID, CustomerID: customerID, Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base}))
	line := f.line(t, types.GenerateUUIDWithPrefix(types.UUID_PREFIX_BANK_TRANSACTION), 100)

	got, err := f.svc.Confirm(f.ctx, line.ID, customerID, []bankline.Line{{InvoiceID: invoiceID, Amount: decimal.NewFromInt(100)}})
	require.NoError(t, err)
	require.Equal(t, types.BankTransactionStatusConfirmed, got.ReconciliationStatus)
	inv, err := f.params.InvoiceRepo.Get(f.ctx, invoiceID)
	require.NoError(t, err)
	require.True(t, inv.AmountRemaining.IsZero(), inv.AmountRemaining.String())
}

// markPaidLookups counts the connection lookups that start a provider mark-paid dispatch.
type markPaidLookups struct {
	connection.Repository
	calls atomic.Int32
}

func (r *markPaidLookups) ListPublishedInScope(ctx context.Context) ([]*connection.Connection, error) {
	r.calls.Add(1)
	return r.Repository.ListPublishedInScope(ctx)
}

// failingLineUpdate fails the confirm's last write, after the invoice is paid.
type failingLineUpdate struct {
	bankline.Repository
}

func (failingLineUpdate) Update(context.Context, *bankline.BankTransaction) error {
	return ierr.NewError("bank line update failed").Mark(ierr.ErrDatabase)
}

// A confirm that rolls back after paying an invoice never told the providers it was paid: mark-paid is dispatched
// only once the confirm commits.
func TestConfirmPG_MarkPaidWaitsForCommit(t *testing.T) {
	f := newPGFixture(t)
	base := types.GetDefaultBaseModel(f.ctx)
	customerID, invoiceID := "cust_markpaid_"+f.run, "inv_markpaid_"+f.run
	require.NoError(t, f.params.CustomerRepo.Create(f.ctx, &customer.Customer{ID: customerID, Name: "Acme", ExternalID: "acme",
		TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base}))
	require.NoError(t, f.params.InvoiceRepo.Create(f.ctx, &invoice.Invoice{ID: invoiceID, CustomerID: customerID, Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base}))
	line := f.line(t, "btxn_markpaid_"+f.run, 100)
	pay := []bankline.Line{{InvoiceID: invoiceID, Amount: decimal.NewFromInt(100)}}

	lookups := &markPaidLookups{Repository: f.params.ConnectionRepo}
	params := f.params
	params.ConnectionRepo = lookups
	params.BankTransactionRepo = failingLineUpdate{Repository: f.params.BankTransactionRepo}
	_, err := NewBankTransactionService(params, nil, nil).Confirm(f.ctx, line.ID, customerID, pay)
	require.Error(t, err)
	require.Zero(t, lookups.calls.Load(), "a rolled-back confirm dispatched mark-paid")
	inv, err := f.params.InvoiceRepo.Get(f.ctx, invoiceID)
	require.NoError(t, err)
	require.Equal(t, types.PaymentStatusPending, inv.PaymentStatus)

	params.BankTransactionRepo = f.params.BankTransactionRepo
	_, err = NewBankTransactionService(params, nil, nil).Confirm(f.ctx, line.ID, customerID, pay)
	require.NoError(t, err)
	require.Equal(t, int32(1), lookups.calls.Load(), "a committed confirm dispatches mark-paid once")
}

// A retry whose run cannot start restores its lines even when the request was cancelled at that moment, so none is
// left reset with no run.
func TestRetryMatchingPG_RestoresAfterCancel(t *testing.T) {
	f := newPGFixture(t)
	imp, err := f.svc.ImportStatement(f.ctx, &bankline.StatementImportRequest{
		FileName: "a.csv", Data: []byte("Date,Description,Credit\n15/11/2026,ACH CREDIT HOOLI,100.00\n16/11/2026,WIRE NIMBUS,50.00\n"), Currency: "usd",
	})
	require.NoError(t, err)
	require.Len(t, imp.LineIDs, 2)
	require.NoError(t, f.svc.MarkSuggestionFailed(f.ctx, imp.FileSHA256))
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	startErr, onStartErr = errors.New("temporal unavailable"), cancel
	t.Cleanup(func() { startErr, onStartErr = nil, nil })

	_, err = f.svc.RetryMatching(ctx, imp.FileSHA256, false)
	require.True(t, ierr.IsServiceUnavailable(err), "%v", err)
	for _, id := range imp.LineIDs {
		line, err := f.params.BankTransactionRepo.Get(f.ctx, id)
		require.NoError(t, err)
		require.Equal(t, types.MatchClassificationSuggestionFailed, line.Classification, id)
	}
}

// Rematch on Postgres updates stale suggestions, suppresses no-op writes across JSONB round-trips, and detects
// invoices updated at or after the pass started.
func TestRematchPG(t *testing.T) {
	f := newPGFixture(t)
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(f.ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	customerID := "cust_rematch_" + f.run
	invAID, invBID := "inv_rm_a_"+f.run, "inv_rm_b_"+f.run
	require.NoError(t, f.params.CustomerRepo.Create(f.ctx, &customer.Customer{
		ID: customerID, Name: "Acme", ExternalID: "acme_" + f.run, TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	for _, spec := range []struct {
		id     string
		number string
		status types.InvoiceStatus
	}{
		{invAID, "INV-RM-A", types.InvoiceStatusVoided},
		{invBID, "INV-RM-B", types.InvoiceStatusFinalized},
	} {
		require.NoError(t, f.params.InvoiceRepo.Create(f.ctx, &invoice.Invoice{
			ID: spec.id, InvoiceNumber: lo.ToPtr(spec.number), CustomerID: customerID, Currency: "usd",
			InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: spec.status, PaymentStatus: types.PaymentStatusPending,
			AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
		}))
	}

	lineID := "btxn_rm_" + f.run
	require.NoError(t, f.params.BankTransactionRepo.CreateBulk(f.ctx, []*bankline.BankTransaction{{
		ID: lineID, IdempotencyKey: "key_" + lineID, FileSHA256: "sha", FileName: "a.csv",
		Amount: decimal.NewFromInt(100), Currency: "usd",
		Classification: types.MatchClassificationExactMatch, ClassifiedAt: &past,
		Suggestions: []*suggestion.Suggestion{
			customerSuggestionFor(customerID),
			staleInvoiceSuggestion(invAID, 100),
		},
		Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
	}}))

	svc := NewBankTransactionService(f.params, nil, invoicesuggestion.NewInvoiceSuggestionService())
	moreWork, err := svc.Rematch(f.ctx)
	require.NoError(t, err)
	require.False(t, moreWork)

	afterFirst, err := f.params.BankTransactionRepo.Get(f.ctx, lineID)
	require.NoError(t, err)
	require.Equal(t, types.MatchClassificationExactMatch, afterFirst.Classification)
	invSug := invoiceSuggestionOf(afterFirst)
	require.NotNil(t, invSug)
	require.Len(t, invSug.Invoices, 1)
	require.Equal(t, invBID, invSug.Invoices[0].InvoiceID)
	firstClassifiedAt := *afterFirst.ClassifiedAt

	// Second pass must suppress writes across the Postgres JSONB round-trip and preserve ClassifiedAt.
	moreWork, err = svc.Rematch(f.ctx)
	require.NoError(t, err)
	require.False(t, moreWork)
	afterSecond, err := f.params.BankTransactionRepo.Get(f.ctx, lineID)
	require.NoError(t, err)
	require.True(t, firstClassifiedAt.Equal(*afterSecond.ClassifiedAt))

	// An invoice updated at or after the pass started must be detected via UpdatedAtGTE on Postgres.
	_, err = f.params.DB.Writer(f.ctx).ExecContext(f.ctx,
		"UPDATE invoices SET updated_at = $1 WHERE id = $2", clock.Now().Add(time.Minute), invBID)
	require.NoError(t, err)
	moreWork, err = svc.Rematch(f.ctx)
	require.NoError(t, err)
	require.True(t, moreWork)
}
