package banktransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"

	entschema "entgo.io/ent/dialect/sql/schema"
	"github.com/flexprice/flexprice/ent/migrate"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type PaymentMatchingSuite struct {
	testutil.BaseServiceTestSuite
	// serviceParams are the stores the services run on.
	serviceParams service.ServiceParams
	matching      PaymentMatchingService
	imports       PaymentImportService
}

func TestPaymentMatching(t *testing.T) {
	suite.Run(t, new(PaymentMatchingSuite))
}

func (s *PaymentMatchingSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	st := s.GetStores()
	s.serviceParams = service.ServiceParams{
		Logger: s.GetLogger(), Config: s.GetConfig(), DB: s.GetDB(),
		CustomerRepo: st.CustomerRepo, InvoiceRepo: st.InvoiceRepo, InvoiceLineItemRepo: st.InvoiceLineItemRepo,
		PaymentRepo: st.PaymentRepo, BankTransactionRepo: st.BankTransactionRepo, RefundRepo: st.RefundRepo,
		CustomerAliasRepo:            st.CustomerAliasRepo,
		EntityIntegrationMappingRepo: st.EntityIntegrationMappingRepo,
		SubRepo:                      st.SubscriptionRepo, SettingsRepo: st.SettingsRepo, WalletRepo: st.WalletRepo, TenantRepo: st.TenantRepo,
		EnvironmentRepo: st.EnvironmentRepo, ConnectionRepo: st.ConnectionRepo, CheckoutSessionRepo: st.CheckoutSessionRepo,
		HostedInvoiceTokenRepo: st.HostedInvoiceTokenRepo, BillingInstalmentRepo: st.BillingInstalmentRepo, CreditNoteRepo: st.CreditNoteRepo,
		EventPublisher: s.GetPublisher(), WebhookPublisher: s.GetWebhookPublisher(), AlertLogsRepo: st.AlertLogsRepo, UserRepo: st.UserRepo,
	}
	s.matching = NewPaymentMatchingService(s.serviceParams, nil)
	s.imports = NewPaymentImportService(s.serviceParams, s.matching)
	s.seedInvoices()
}

// seedInvoices mirrors the open invoices the test statements were written against.
func (s *PaymentMatchingSuite) seedInvoices() {
	ctx := s.GetContext()
	due := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	invoices := []struct {
		customer, name, number, currency string
		amount                           int64
	}{
		{"cust_ember", "Ember Foods", "MOCK-ND-45", "usd", 9065},
		{"cust_granite", "Granite Systems", "MOCK-ND-22", "usd", 8934},
		{"cust_iris", "Iris Energy", "MOCK-OD-44-2", "usd", 6693},
		{"cust_iris", "Iris Energy", "MOCK-OD-44-3", "usd", 6964},
		{"cust_nimbus", "Nimbus Logistics", "MOCK-HD-9-1", "usd", 6736},
		{"cust_nimbus", "Nimbus Logistics", "MOCK-HD-9-2", "usd", 7007},
		{"cust_delta_foods", "Delta Foods", "MOCK-ND-44", "usd", 8668},
		{"cust_juniper", "Juniper Energy", "MOCK-OD-45-1", "usd", 7035},
		{"cust_maple", "Maple Energy", "MOCK-OD-46-1", "usd", 7035},
		{"cust_oak", "Oak Energy", "MOCK-OD-47-1", "usd", 7035},
		{"cust_cobalt", "Cobalt Analytics", "MOCK-CH-3-2", "usd", 6551},
		{"cust_summit", "Summit Foods", "MOCK-FX-Z-INR_OD", "inr", 4620},
		{"cust_delta_freight", "Delta Freight", "INV-202611-00001", "usd", 30000},
		{"cust_willow", "Willow Media", "MOCK-OD-33-1", "usd", 6579},
		{"cust_orchid", "Orchid Analytics", "MOCK-CH-15-1", "usd", 6000},
		{"cust_orchid", "Orchid Analytics", "MOCK-CH-15-2", "usd", 7743},
	}
	seen := map[string]bool{}
	for i, spec := range invoices {
		if !seen[spec.customer] {
			s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
				ID: spec.customer, ExternalID: "ext_" + spec.customer, Name: spec.name, BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			seen[spec.customer] = true
		}
		dueDate := due.AddDate(0, 0, i)
		s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
			ID: "inv_" + spec.number, InvoiceNumber: lo.ToPtr(spec.number), CustomerID: spec.customer,
			InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
			Currency: spec.currency, Total: decimal.NewFromInt(spec.amount), AmountDue: decimal.NewFromInt(spec.amount),
			AmountRemaining: decimal.NewFromInt(spec.amount), DueDate: &dueDate, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
}

func (s *PaymentMatchingSuite) importStatement(ctx context.Context, name string) *dto.PaymentImportResponse {
	return s.importData(ctx, name, readStatementFixture(s.T(), name), dto.PaymentImportRequest{BankAccountLabel: "HDFC 1234"})
}

// importData previews the file, then commits it with the same choices, as the console does.
func (s *PaymentMatchingSuite) importData(ctx context.Context, name string, data []byte, req dto.PaymentImportRequest) *dto.PaymentImportResponse {
	upload := PaymentImportUpload{FileName: name, Data: data, Request: req}
	preview, err := s.imports.Preview(ctx, upload)
	s.Require().NoError(err)
	s.Equal(types.PaymentImportStatusPreviewed, preview.Status)
	committed, err := s.imports.Commit(ctx, upload)
	s.Require().NoError(err)
	return committed
}

func upload(name string, data []byte, req dto.PaymentImportRequest) PaymentImportUpload {
	return PaymentImportUpload{FileName: name, Data: data, Request: req}
}

// classifications maps each bank line's payer to it, oldest first; the second Cobalt line gets a suffix.
func (s *PaymentMatchingSuite) classifications(ctx context.Context) map[string]*dto.BankTransactionResponse {
	filter := &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()}
	filter.Sort, filter.Order = lo.ToPtr("received_at"), lo.ToPtr("asc")
	list, err := s.matching.ListTransactions(ctx, filter)
	s.Require().NoError(err)
	result := map[string]*dto.BankTransactionResponse{}
	for _, item := range list.Items {
		s.Require().NotNil(item.BankTransaction)
		key := lo.FromPtr(item.BankTransaction.PayerName)
		if _, ok := result[key]; ok {
			key += " #2"
		}
		result[key] = item.BankTransaction
	}
	return result
}

func (s *PaymentMatchingSuite) line(ctx context.Context, id string) *bankline.BankTransaction {
	line, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
	s.Require().NoError(err)
	return line
}

func (s *PaymentMatchingSuite) invoice(ctx context.Context, id string) *invoice.Invoice {
	inv, err := s.GetStores().InvoiceRepo.Get(ctx, id)
	s.Require().NoError(err)
	return inv
}

// payments are every payment stored, for asserting what a confirmation wrote.
func (s *PaymentMatchingSuite) payments(ctx context.Context) []*payment.Payment {
	payments, err := s.GetStores().PaymentRepo.List(ctx, types.NewNoLimitPaymentFilter())
	s.Require().NoError(err)
	return payments
}

// requireFitsColumns fails when a written value is longer than its varchar column; the in-memory stores don't check.
func (s *PaymentMatchingSuite) requireFitsColumns(table *entschema.Table, values map[string]*string) {
	for _, column := range table.Columns {
		value, ok := values[column.Name]
		if !ok || value == nil {
			continue
		}
		var size int
		if _, err := fmt.Sscanf(column.SchemaType["postgres"], "varchar(%d)", &size); err != nil {
			continue
		}
		s.LessOrEqual(len([]rune(*value)), size, "%s.%s = %q", table.Name, column.Name, *value)
	}
}

// secondInsertFails writes the first batch of an import and fails the next.
type secondInsertFails struct {
	bankline.Repository
	calls int
}

func (r *secondInsertFails) CreateBulk(ctx context.Context, lines []*bankline.BankTransaction) error {
	r.calls++
	if r.calls > 1 {
		return ierr.NewError("forced failure").Mark(ierr.ErrDatabase)
	}
	return r.Repository.CreateBulk(ctx, lines)
}

func split(writeOff int64, lines ...types.BankTransactionSplitLine) *types.BankTransactionSplit {
	return &types.BankTransactionSplit{Lines: lines, WrittenOffAmount: decimal.NewFromInt(writeOff)}
}

func pays(invoiceID string, amount int64) types.BankTransactionSplitLine {
	return types.BankTransactionSplitLine{InvoiceID: invoiceID, Amount: decimal.NewFromInt(amount)}
}

func (s *PaymentMatchingSuite) TestStatementImportClassifiesAsTheREADMEExpects() {
	ctx := s.GetContext()

	first := s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	s.Equal(types.PaymentImportStatusCommitted, first.Status)
	s.Equal(map[string]int{"NEW": 12, "DEBIT_IGNORED": 1, "created": 12}, first.Summary, "a processor payout is a line like any other, ignored by hand")

	got := s.classifications(ctx)
	want := map[string]types.MatchClassification{
		"EMBER FOODS":            types.MatchClassificationExactMatch,
		"GRANITE SYSTEMS INC":    types.MatchClassificationPartialPayment,
		"IRIS ENERGY LLC":        types.MatchClassificationMultipleInvoices,
		"NIMBUS LOGISTICS":       types.MatchClassificationLikelyMatch, // found by name, so a subset is only likely
		"DELTA FOODS":            types.MatchClassificationOverpayment,
		"JUNIPER ENERGY PVT LTD": types.MatchClassificationLikelyMatch,
		"HOOLI INC":              types.MatchClassificationUnknownCustomer,
		"COBALT ANALYTICS":       types.MatchClassificationExactMatch,
		"COBALT ANALYTICS #2":    types.MatchClassificationDoublePayment,
		"SUMMIT FOODS":           types.MatchClassificationCurrencyMismatch,
		"DELTA FREIGHT":          types.MatchClassificationExactMatch,
	}
	for payer, classification := range want {
		item, ok := got[payer]
		s.Require().True(ok, payer)
		s.Require().NotNil(item.Match, payer)
		s.Equal(classification, item.Match.Classification, payer)
		s.Equal(types.BankTransactionStatusPending, item.ReconciliationStatus, payer)
	}
	s.Equal("SUBSET", string(got["NIMBUS LOGISTICS"].Match.RuleFired))
	s.Equal([]string{"MOCK-HD-9-1", "MOCK-HD-9-2"}, lo.Map(got["NIMBUS LOGISTICS"].Match.Candidates, func(c types.MatchCandidate, _ int) string { return c.InvoiceNumber }))

	s.Run("a suggestion carries where the money would go, the rest left not applied", func() {
		delta := got["DELTA FOODS"].Match.SuggestedSplit
		s.Require().NotNil(delta)
		s.Equal([]dto.BankTransactionSplitLineResponse{{InvoiceID: "inv_MOCK-ND-44", InvoiceNumber: "MOCK-ND-44", Amount: decimal.NewFromInt(8668)}}, delta.Lines)
		s.True(decimal.NewFromInt(332).Equal(delta.WrittenOffAmount))
		iris := got["IRIS ENERGY LLC"].Match.SuggestedSplit
		s.Require().NotNil(iris)
		s.Len(iris.Lines, 2)
		s.True(iris.WrittenOffAmount.IsZero())
		s.Nil(got["HOOLI INC"].Match.SuggestedSplit, "an unknown customer suggests nowhere")
		s.Nil(got["COBALT ANALYTICS #2"].Match.SuggestedSplit, "a double payment needs a person")
		s.Equal("cust_ember", got["EMBER FOODS"].Match.SuggestedCustomer.ID)
		s.Nil(got["EMBER FOODS"].Customer, "a suggestion is not the person's choice")
	})

	s.Run("until a person confirms, nothing reaches payments or invoices", func() {
		s.Empty(s.payments(ctx))
		s.True(decimal.NewFromInt(9065).Equal(s.invoice(ctx, "inv_MOCK-ND-45").AmountRemaining))
	})

	second := s.importStatement(ctx, "acme-sandbox-statement-nov-2-overlap.csv")
	s.Equal(map[string]int{"ALREADY_IMPORTED": 4, "NEW": 2, "created": 2}, second.Summary)
	got = s.classifications(ctx)
	s.Equal(types.MatchClassificationExactMatch, got["WILLOW MEDIA"].Match.Classification)
	s.Equal(types.MatchClassificationLikelyMatch, got["ORCHID ANALYTICS"].Match.Classification, "found by name, so a subset is only likely")

	again, err := s.imports.Preview(ctx, upload("acme-sandbox-statement-nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv"), dto.PaymentImportRequest{BankAccountLabel: "HDFC 1234"}))
	s.Require().NoError(err)
	s.Equal(12, again.Summary["ALREADY_IMPORTED"])
	s.Equal(0, again.NewLines)
	s.Require().NotNil(again.AlreadyImportedFile, "the same file was imported before")
	s.Equal(12, again.AlreadyImportedFile.Lines)
	s.Equal("acme-sandbox-statement-nov-1.csv", again.AlreadyImportedFile.FileName)
	s.Equal(2, second.NewLines)
	s.Nil(second.AlreadyImportedFile, "another file with some of the same rows is not the same file")
}

func (s *PaymentMatchingSuite) TestImportLifecycle() { //lint:ignore CL003 one import ledger whose steps build on the lines the earlier steps wrote
	ctx := s.GetContext()
	data := readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")
	lines := func() []*bankline.BankTransaction {
		all, err := s.GetStores().BankTransactionRepo.List(ctx, types.NewNoLimitBankTransactionFilter())
		s.Require().NoError(err)
		return all
	}

	s.Run("a mapping that does not fit is a 400 and writes nothing", func() {
		_, err := s.imports.Commit(ctx, upload("n.csv", data, dto.PaymentImportRequest{
			BankAccountLabel: "HDFC 1234",
			Mapping:          types.StatementMapping{"date": "Date", "credit": "Credit"},
		}))
		s.True(ierr.IsValidation(err), "%v", err)
		s.Empty(lines())
	})

	s.Run("committing the same file twice writes its rows once", func() {
		first, err := s.imports.Commit(ctx, upload("n.csv", data, dto.PaymentImportRequest{BankAccountLabel: "HDFC 1234"}))
		s.Require().NoError(err)
		s.Equal(12, first.Summary["created"])
		preview, err := s.imports.Preview(ctx, upload("n (1).csv", data, dto.PaymentImportRequest{BankAccountLabel: "HDFC 1234"}))
		s.Require().NoError(err)
		s.Equal(12, preview.Summary["ALREADY_IMPORTED"])
		s.Equal(0, preview.NewLines)
		s.NotEmpty(preview.Rows[0].ExistingBankTransactionID)
		s.Require().NotNil(preview.AlreadyImportedFile)
		s.Equal("n.csv", preview.AlreadyImportedFile.FileName, "the name it had when first imported")

		_, err = s.imports.Commit(ctx, upload("n (1).csv", data, dto.PaymentImportRequest{BankAccountLabel: "HDFC 1234"}))
		s.True(ierr.IsAlreadyExists(err), "a commit with nothing new is a 409: %v", err)
		s.Contains(cerrors.FlattenHints(err), "This file was already imported on")
		s.Len(lines(), 12, "nothing more is written")
	})

	s.Run("a statement with no credit has nothing to import", func() {
		debits := []byte("Date,Narration,Amount,Currency\n2026-11-20,ATM WDL,-500.00,USD\n")
		preview, err := s.imports.Preview(ctx, upload("debits.csv", debits, dto.PaymentImportRequest{BankAccountLabel: "Debit Bank"}))
		s.Require().NoError(err)
		s.Equal(0, preview.NewLines)
		s.Nil(preview.AlreadyImportedFile)
		_, err = s.imports.Commit(ctx, upload("debits.csv", debits, dto.PaymentImportRequest{BankAccountLabel: "Debit Bank"}))
		s.True(ierr.IsValidation(err), "a 400, not a silent no-op: %v", err)
	})

	s.Run("each line records the file it came from and who uploaded it, and writes no payment", func() {
		s.GetStores().BankTransactionRepo.(*testutil.InMemoryBankTransactionStore).Clear()
		done, err := s.imports.Commit(ctx, upload("Nov statement.csv", data, dto.PaymentImportRequest{BankAccountLabel: "Source Bank"}))
		s.Require().NoError(err)
		sum := sha256.Sum256(data)
		s.Equal(hex.EncodeToString(sum[:]), done.ContentSHA256)
		line := s.line(ctx, done.Rows[0].BankTransactionID)
		s.Equal(types.GetUserID(ctx), line.CreatedBy)
		s.Equal(done.Rows[0].ExternalID, line.Fingerprint)
		s.Equal("Nov statement.csv", lo.FromPtr(line.FileName))
		s.Equal(done.ContentSHA256, lo.FromPtr(line.FileSHA256))
		s.Equal(types.BankTransactionStatusPending, line.ReconciliationStatus)
		s.Equal("NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45 · UTR HDFCN52026112000123", lo.FromPtr(line.Narration), "the reference column follows the narration")
		s.Equal("2026-11-20", line.ValueDate.Format("2006-01-02"))
		s.Empty(s.payments(ctx))
	})

	s.Run("a row another upload wrote first, between the check and the insert, becomes already imported", func() {
		s.GetStores().BankTransactionRepo.(*testutil.InMemoryBankTransactionStore).Clear()
		csv := "Date,Narration,Credit,Currency\n2026-11-20,WIRE IN HOOLI INC,2000.00,USD\n2026-11-21,WIRE IN GLOBEX CORP,1500.00,USD\n"
		svc := s.imports.(*paymentImportService)
		imp, _, err := svc.load(ctx, upload("race.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Race Bank"}))
		s.Require().NoError(err)
		_, err = s.imports.Commit(ctx, upload("race.csv", []byte(csv[:strings.LastIndex(strings.TrimSuffix(csv, "\n"), "\n")+1]), dto.PaymentImportRequest{BankAccountLabel: "Race Bank"}))
		s.Require().NoError(err)

		created, err := svc.writeLines(types.WithForceWriter(ctx), imp)
		s.Require().NoError(err)
		s.Len(created, 1)
		s.Equal(types.StatementRowStatusAlreadyImported, imp.Rows[0].Status)
		s.NotEmpty(imp.Rows[0].ExistingBankTransactionID)
		s.Equal(types.StatementRowStatusNew, imp.Rows[1].Status)
	})

	s.Run("a statement longer than one insert batch is written in full and classified", func() {
		var b strings.Builder
		b.WriteString("Date,Narration,Credit,Currency\n")
		for i := 0; i < 2*paymentImportBatch+37; i++ {
			b.WriteString(fmt.Sprintf("2026-10-%02d,NEFT CR BULK PAYER %d,%d.00,USD\n", i%28+1, i, 100+i))
		}
		done, err := s.imports.Commit(ctx, upload("bulk.csv", []byte(b.String()), dto.PaymentImportRequest{BankAccountLabel: "Bulk Bank"}))
		s.Require().NoError(err)
		s.Equal(2*paymentImportBatch+37, done.Summary["created"])
		s.True(lo.EveryBy(done.Rows, func(r types.StatementRow) bool { return r.BankTransactionID != "" }))
		s.True(lo.EveryBy(done.Rows, func(r types.StatementRow) bool { return s.line(ctx, r.BankTransactionID).Classification != nil }))
	})

	s.Run("lines written before a failed insert are still classified", func() {
		var b strings.Builder
		b.WriteString("Date,Narration,Credit,Currency\n")
		for i := 0; i < paymentImportBatch+5; i++ {
			b.WriteString(fmt.Sprintf("2026-09-%02d,NEFT CR PARTIAL PAYER %d,%d.00,USD\n", i%28+1, i, 100+i))
		}
		params := s.serviceParams
		params.BankTransactionRepo = &secondInsertFails{Repository: s.GetStores().BankTransactionRepo}
		_, err := NewPaymentImportService(params, NewPaymentMatchingService(params, nil)).Commit(ctx, upload("partial.csv", []byte(b.String()), dto.PaymentImportRequest{BankAccountLabel: "Partial Bank"}))
		s.Require().Error(err)

		filter := types.NewNoLimitBankTransactionFilter()
		lines, err := s.GetStores().BankTransactionRepo.List(ctx, filter)
		s.Require().NoError(err)
		partial := lo.Filter(lines, func(l *bankline.BankTransaction, _ int) bool { return lo.FromPtr(l.FileName) == "partial.csv" })
		s.Len(partial, paymentImportBatch)
		s.True(lo.EveryBy(partial, func(l *bankline.BankTransaction) bool { return l.Classification != nil }))
	})

	s.Run("ambiguous dates need a date order at commit, which the account remembers", func() {
		csv := "Date,Narration,Credit,Currency\n03/11/2026,WIRE IN HOOLI INC,2000.00,USD\n04/11/2026,WIRE IN GLOBEX CORP,1500.00,USD\n"
		req := dto.PaymentImportRequest{BankAccountLabel: "Dates Bank"}
		preview, err := s.imports.Preview(ctx, upload("d.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Equal(types.StatementDateOrderSourceGuessed, lo.FromPtr(preview.DateOrderSource))

		_, err = s.imports.Commit(ctx, upload("d.csv", []byte(csv), req))
		s.True(ierr.IsValidation(err), "%v", err)

		req.DateOrder = types.StatementDateOrderMonthFirst
		done, err := s.imports.Commit(ctx, upload("d.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Equal("2026-03-11", done.Rows[0].ValueDate.Format("2006-01-02"))

		next, err := s.imports.Preview(ctx, upload("d2.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "dates  bank"}))
		s.Require().NoError(err)
		s.True(next.DetectedBankAccount.KnownAccount)
		s.Equal(types.StatementDateOrderSourceSaved, lo.FromPtr(next.DateOrderSource))
		s.Equal(types.StatementDateOrderMonthFirst, lo.FromPtr(next.DateOrder))
	})

	s.Run("the same statement as XLSX adds nothing", func() {
		s.GetStores().BankTransactionRepo.(*testutil.InMemoryBankTransactionStore).Clear()
		s.importData(ctx, "n.csv", data, dto.PaymentImportRequest{BankAccountLabel: "Override Bank"})
		header := []xlsxCell{{"A1", "s", "Date"}, {"B1", "s", "Description"}, {"C1", "s", "Reference No"}, {"D1", "s", "Debit"}, {"E1", "s", "Credit"}, {"F1", "s", "Balance"}, {"G1", "s", "Currency"}}
		xlsx := buildXLSX(s.T(), [][]xlsxCell{
			header,
			{{"A2", "", "46346"}, {"B2", "s", "NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45"}, {"C2", "s", "UTR HDFCN52026112000123"}, {"E2", "", "9065"}, {"F2", "", "259065"}, {"G2", "s", "USD"}},
		})
		preview, err := s.imports.Preview(ctx, upload("n.xlsx", xlsx, dto.PaymentImportRequest{BankAccountLabel: "Override Bank"}))
		s.Require().NoError(err)
		s.Equal(map[string]int{"ALREADY_IMPORTED": 1}, preview.Summary)
		s.Equal(0, preview.NewLines)
		s.Nil(preview.AlreadyImportedFile, "another file, though its one row was imported from the CSV")
		_, err = s.imports.Commit(ctx, upload("n.xlsx", xlsx, dto.PaymentImportRequest{BankAccountLabel: "Override Bank"}))
		s.True(ierr.IsAlreadyExists(err), "%v", err)
		s.Contains(cerrors.FlattenHints(err), "Every credit in this statement is already imported")
	})

	s.Run("a bank transaction id is one line, in a file and across files", func() {
		csv := "Date,Narration,Txn ID,Credit,Currency\n2026-11-20,WIRE IN HOOLI INC,T-77,2000.00,USD\n2026-11-21,WIRE IN HOOLI INC,T-77,2000.00,USD\n"
		done := s.importData(ctx, "t.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Txn Bank"})
		s.Equal(map[string]int{"NEW": 1, "CONFLICT": 1, "created": 1}, done.Summary)
		s.False(done.ClassificationPending, "classified before answering, so nothing is pending")
		s.Equal("an earlier row of this file has the same transaction id", done.Rows[1].Error)

		changed := strings.Replace(csv, "2000.00", "2100.00", 1)
		again, err := s.imports.Preview(ctx, upload("t2.csv", []byte(changed), dto.PaymentImportRequest{BankAccountLabel: "Txn Bank"}))
		s.Require().NoError(err)
		s.Equal(types.StatementRowStatusConflict, again.Rows[0].Status)
		s.Equal(done.Rows[0].BankTransactionID, again.Rows[0].ExistingBankTransactionID)
		s.Equal(0, again.NewLines)
	})
}

// Confirming writes one payment per invoice through the invoice payment path and keeps the rest on the line, not
// applied; the line is one transaction row however many payments it wrote.
func (s *PaymentMatchingSuite) TestConfirmWritesPaymentsAndInvoices() { //lint:ignore CL003 the steps share one imported statement and the last counts what the earlier ones confirmed
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)

	s.Run("a multi-invoice suggestion confirms as one payment per invoice", func() {
		iris := got["IRIS ENERGY LLC"]
		confirmed, err := s.matching.Confirm(ctx, iris.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusConfirmed, confirmed.ReconciliationStatus)
		s.Equal("cust_iris", confirmed.Customer.ID, "the suggested customer becomes the confirmed one")
		s.NotNil(confirmed.ConfirmedAt)
		s.True(confirmed.CanUndo)
		s.Nil(confirmed.UndoBlockedReason)
		s.Require().Len(confirmed.Payments, 2)
		for _, p := range confirmed.Payments {
			s.Equal(types.PaymentDestinationTypeInvoice, p.DestinationType)
			s.Equal(types.PaymentStatusSucceeded, p.PaymentStatus)
		}
		for _, id := range []string{"inv_MOCK-OD-44-2", "inv_MOCK-OD-44-3"} {
			inv := s.invoice(ctx, id)
			s.Equal(types.PaymentStatusSucceeded, inv.PaymentStatus, id)
			s.True(inv.AmountRemaining.IsZero(), id)
			s.NotNil(inv.PaidAt, id)
		}
		stored := lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == iris.ID })
		s.Len(stored, 2)
		s.Equal(types.PaymentMethodTypeOffline, stored[0].PaymentMethodType)
		s.Equal(stored[0].CreatedAt, lo.FromPtr(stored[0].SucceededAt), "succeeded when the confirmation recorded it, not on the value date")

		again, err := s.matching.Confirm(ctx, iris.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err, "confirming a confirmed line is a safe retry")
		s.Len(again.Payments, 2)
		s.Len(lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == iris.ID }), 2)
	})

	s.Run("an overpayment pays the invoice and leaves the rest on the line, not applied", func() {
		delta := got["DELTA FOODS"]
		confirmed, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		s.Require().Len(confirmed.Payments, 1, "only the invoice is paid")
		s.Equal(types.PaymentDestinationTypeInvoice, confirmed.Payments[0].DestinationType)
		s.True(decimal.NewFromInt(8668).Equal(confirmed.Payments[0].Amount))
		s.True(decimal.NewFromInt(332).Equal(confirmed.Split.WrittenOffAmount))
		s.True(s.invoice(ctx, "inv_MOCK-ND-44").AmountRemaining.IsZero())

		wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, "cust_delta_foods")
		s.Require().NoError(err)
		s.Empty(wallets, "a bank line never touches wallets")
	})

	s.Run("a person's split with a write-off: the write-off stays on the line", func() {
		granite := got["GRANITE SYSTEMS INC"]
		_, err := s.matching.UpdateBankTransaction(ctx, granite.ID, dto.UpdateBankTransactionRequest{Split: split(100, pays("inv_MOCK-ND-22", 4900))})
		s.Require().NoError(err)
		s.Empty(lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == granite.ID }), "saving a split moves no money")

		confirmed, err := s.matching.Confirm(ctx, granite.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		s.Require().Len(confirmed.Payments, 1, "a write-off writes no payment")
		s.True(decimal.NewFromInt(100).Equal(confirmed.Split.WrittenOffAmount))
		inv := s.invoice(ctx, "inv_MOCK-ND-22")
		s.True(decimal.NewFromInt(4034).Equal(inv.AmountRemaining), "remaining %s", inv.AmountRemaining)
		s.Equal(types.PaymentStatusPending, inv.PaymentStatus)
	})

	s.Run("a confirmed line is one row of the transactions list", func() {
		list, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: types.PaymentViewMatched})
		s.Require().NoError(err)
		s.Len(list.Items, 3)
		s.True(lo.EveryBy(list.Items, func(t *dto.TransactionResponse) bool { return t.BankTransaction != nil }))
	})

	s.Run("every generated value fits its Postgres column", func() {
		for _, p := range s.payments(ctx) {
			s.requireFitsColumns(migrate.PaymentsTable, map[string]*string{
				"id": &p.ID, "idempotency_key": &p.IdempotencyKey, "destination_id": &p.DestinationID,
				"currency": &p.Currency, "bank_transaction_id": p.BankTransactionID,
			})
		}
		lines, err := s.GetStores().BankTransactionRepo.List(ctx, types.NewNoLimitBankTransactionFilter())
		s.Require().NoError(err)
		for _, l := range lines {
			s.requireFitsColumns(migrate.BankTransactionsTable, map[string]*string{
				"id": &l.ID, "fingerprint": &l.Fingerprint, "transaction_key": l.TransactionKey, "file_sha256": l.FileSHA256,
				"file_name": l.FileName, "currency": &l.Currency, "payer_name": l.PayerName, "payer_account": l.PayerAccount,
				"classification": (*string)(l.Classification), "classification_version": l.ClassificationVersion,
				"suggested_customer_id": l.SuggestedCustomerID, "customer_id": l.CustomerID, "confirmed_by": l.ConfirmedBy,
			})
		}
		for _, a := range s.GetStores().CustomerAliasRepo.(*testutil.InMemoryCustomerAliasStore).All() {
			s.requireFitsColumns(migrate.CustomerAliasesTable, map[string]*string{
				"id": &a.ID, "customer_id": &a.CustomerID, "value_normalized": &a.ValueNormalized, "source_id": a.SourceID,
			})
		}
	})
}

func (s *PaymentMatchingSuite) TestConfirmValidatesTheSplit() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	hooli, ember := got["HOOLI INC"], got["EMBER FOODS"]
	credit := s.invoice(ctx, "inv_MOCK-OD-46-1")
	credit.Metadata = types.Metadata{"wallet_transaction_id": "wtx_purchase"}
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, credit))

	cases := map[string]struct {
		id    string
		req   dto.ConfirmBankTransactionRequest
		check func(error) bool
	}{
		"nothing chosen and nothing suggested": {hooli.ID, dto.ConfirmBankTransactionRequest{}, ierr.IsValidation},
		"a split that does not add up":         {ember.ID, dto.ConfirmBankTransactionRequest{Split: split(0, pays("inv_MOCK-ND-45", 9000))}, ierr.IsValidation},
		"an invoice of another customer":       {ember.ID, dto.ConfirmBankTransactionRequest{Split: split(131, pays("inv_MOCK-ND-22", 8934)), CustomerID: lo.ToPtr("cust_ember")}, ierr.IsValidation},
		"more than the invoice is for":         {ember.ID, dto.ConfirmBankTransactionRequest{Split: split(0, pays("inv_MOCK-OD-33-1", 9065)), CustomerID: lo.ToPtr("cust_willow")}, ierr.IsValidation},
		"a purchased-credit invoice":           {ember.ID, dto.ConfirmBankTransactionRequest{Split: split(2030, pays("inv_MOCK-OD-46-1", 7035)), CustomerID: lo.ToPtr("cust_maple")}, ierr.IsValidation},
		"a customer that does not exist":       {hooli.ID, dto.ConfirmBankTransactionRequest{Split: split(2000), CustomerID: lo.ToPtr("cust_missing")}, ierr.IsNotFound},
		"an invoice in another currency":       {ember.ID, dto.ConfirmBankTransactionRequest{Split: split(4445, pays("inv_MOCK-FX-Z-INR_OD", 4620)), CustomerID: lo.ToPtr("cust_summit")}, ierr.IsValidation},
		"an invoice amount finer than the currency": {ember.ID, dto.ConfirmBankTransactionRequest{Split: &types.BankTransactionSplit{
			Lines:            []types.BankTransactionSplitLine{{InvoiceID: "inv_MOCK-ND-45", Amount: decimal.RequireFromString("9064.995")}},
			WrittenOffAmount: decimal.RequireFromString("0.005"),
		}, CustomerID: lo.ToPtr("cust_ember")}, ierr.IsValidation},
	}
	for name, tc := range cases {
		_, err := s.matching.Confirm(ctx, tc.id, tc.req)
		s.True(tc.check(err), "%s: %v", name, err)
	}
	s.Empty(s.payments(ctx), "a refused confirmation writes nothing")
	s.Equal(types.BankTransactionStatusPending, s.line(ctx, ember.ID).ReconciliationStatus)

	s.Run("a split saved without a customer keeps the customer it was checked for", func() {
		line := s.line(ctx, got["COBALT ANALYTICS"].ID)
		s.Require().Nil(line.CustomerID)
		s.Require().NotEmpty(lo.FromPtr(line.SuggestedCustomerID))
		_, err := s.matching.UpdateBankTransaction(ctx, line.ID, dto.UpdateBankTransactionRequest{Split: split(line.Amount.IntPart())})
		s.Require().NoError(err)
		s.Equal(line.SuggestedCustomerID, s.line(ctx, line.ID).CustomerID)
	})

	s.Run("an invoice paid elsewhere since the split was saved is a 409", func() {
		_, err := s.matching.UpdateBankTransaction(ctx, ember.ID, dto.UpdateBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember"), Split: split(0, pays("inv_MOCK-ND-45", 9065))})
		s.Require().NoError(err)
		inv := s.invoice(ctx, "inv_MOCK-ND-45")
		inv.AmountPaid, inv.AmountRemaining = decimal.NewFromInt(100), decimal.NewFromInt(8965)
		s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))
		_, err = s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
		s.True(ierr.IsVersionConflict(err), "%v", err)
		s.Empty(s.payments(ctx))
	})

	s.Run("changing the customer clears a split made for the previous one", func() {
		s.Require().NotNil(s.line(ctx, ember.ID).Split)
		_, err := s.matching.UpdateBankTransaction(ctx, ember.ID, dto.UpdateBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow")})
		s.Require().NoError(err)
		line := s.line(ctx, ember.ID)
		s.Equal("cust_willow", lo.FromPtr(line.CustomerID))
		s.Nil(line.Split, "Ember's invoice cannot be paid for Willow")
		s.Equal("cust_willow", lo.FromPtr(line.SuggestedCustomerID), "the suggestion follows the person's customer")
		s.True(line.Evidence().SplitLeftToPerson)
		s.Nil(line.ChosenSplit(), "no invoice of the matcher's customer is left to confirm")
		for _, candidate := range line.Evidence().Candidates {
			s.Equal("cust_willow", candidate.CustomerID)
		}
		_, err = s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
		s.True(ierr.IsValidation(err), "nothing is confirmed for Willow until the person places the money: %v", err)
	})

	s.Run("only a pending line can be edited, ignored or marked duplicate", func() {
		_, err := s.matching.Ignore(ctx, hooli.ID, dto.BankTransactionReasonRequest{Reason: "not a customer payment"})
		s.Require().NoError(err)
		_, err = s.matching.UpdateBankTransaction(ctx, hooli.ID, dto.UpdateBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember")})
		s.True(ierr.IsVersionConflict(err), "%v", err)
		_, err = s.matching.Confirm(ctx, hooli.ID, dto.ConfirmBankTransactionRequest{})
		s.True(ierr.IsVersionConflict(err), "%v", err)
		_, err = s.matching.Ignore(ctx, hooli.ID, dto.BankTransactionReasonRequest{})
		s.True(ierr.IsValidation(err), "a reason is required: %v", err)
	})
}

// Undo is allowed while every effect is internal: payments voided, invoices reopened.
func (s *PaymentMatchingSuite) TestUndoReversesAConfirmation() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	delta := got["DELTA FOODS"]
	confirmed, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	s.Require().Len(confirmed.Payments, 1)

	_, err = s.matching.Reopen(ctx, delta.ID, dto.BankTransactionReasonRequest{})
	s.True(ierr.IsValidation(err), "an undo needs a reason: %v", err)

	updatedBefore := s.webhooks(types.WebhookEventPaymentUpdated)
	reopened, err := s.matching.Reopen(ctx, delta.ID, dto.BankTransactionReasonRequest{Reason: "wrong customer"})
	s.Require().NoError(err)
	s.Equal(updatedBefore+1, s.webhooks(types.WebhookEventPaymentUpdated), "payment.updated for the voided payment")
	s.Equal(types.BankTransactionStatusPending, reopened.ReconciliationStatus)
	s.Empty(reopened.Payments)
	s.Equal("wrong customer", lo.FromPtr(s.line(ctx, delta.ID).ReconciliationReason), "the undo reason is stored for the audit log snapshot")
	s.Nil(reopened.Ignore, "a pending line shows no ignore block")
	s.Nil(reopened.ConfirmedAt)

	inv := s.invoice(ctx, "inv_MOCK-ND-44")
	s.Equal(types.PaymentStatusPending, inv.PaymentStatus, "the invoice is open again")
	s.True(decimal.NewFromInt(8668).Equal(inv.AmountRemaining))
	s.True(inv.AmountPaid.IsZero())
	s.Nil(inv.PaidAt)
	for _, p := range lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == delta.ID }) {
		s.Equal(types.PaymentStatusVoided, p.PaymentStatus)
	}

	s.Run("it confirms again with a fresh payment", func() {
		again, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		s.Len(again.Payments, 1)
		s.True(s.invoice(ctx, "inv_MOCK-ND-44").AmountRemaining.IsZero())
	})

	s.Run("reopening an ignored line clears the mark; a pending line cannot be reopened", func() {
		hooli := got["HOOLI INC"]
		_, err := s.matching.Reopen(ctx, hooli.ID, dto.BankTransactionReasonRequest{Reason: "x"})
		s.True(ierr.IsVersionConflict(err), "%v", err)
		_, err = s.matching.Ignore(ctx, hooli.ID, dto.BankTransactionReasonRequest{Reason: "processor payout"})
		s.Require().NoError(err)
		back, err := s.matching.Reopen(ctx, hooli.ID, dto.BankTransactionReasonRequest{Reason: "a customer wire after all"})
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusPending, back.ReconciliationStatus)
		s.Nil(back.Ignore)
	})
}

// Once any payment or invoice of the line is synced to an external provider, undo is refused.
func (s *PaymentMatchingSuite) TestUndoIsBlockedOnceSyncedExternally() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)

	shown := map[string]string{"the payment was pushed to QuickBooks": "QuickBooks", "the invoice lives in Zoho Books": "Zoho Books"}
	for name, mapping := range map[string]func(*dto.BankTransactionResponse) *entityintegrationmapping.EntityIntegrationMapping{
		"the payment was pushed to QuickBooks": func(line *dto.BankTransactionResponse) *entityintegrationmapping.EntityIntegrationMapping {
			return &entityintegrationmapping.EntityIntegrationMapping{EntityID: line.Payments[0].ID, EntityType: types.IntegrationEntityTypePayment, ProviderType: string(types.SecretProviderQuickBooks), ProviderEntityID: "qb_1"}
		},
		"the invoice lives in Zoho Books": func(line *dto.BankTransactionResponse) *entityintegrationmapping.EntityIntegrationMapping {
			return &entityintegrationmapping.EntityIntegrationMapping{EntityID: line.Payments[0].DestinationID, EntityType: types.IntegrationEntityTypeInvoice, ProviderType: string(types.SecretProviderZohoBooks), ProviderEntityID: "zoho_1"}
		},
	} {
		payer := lo.Ternary(strings.Contains(name, "QuickBooks"), "EMBER FOODS", "DELTA FREIGHT")
		confirmed, err := s.matching.Confirm(ctx, got[payer].ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err, name)
		m := mapping(confirmed)
		m.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING)
		m.EnvironmentID = types.GetEnvironmentID(ctx)
		m.BaseModel = types.GetDefaultBaseModel(ctx)
		s.Require().NoError(s.GetStores().EntityIntegrationMappingRepo.Create(ctx, m), name)

		line, err := s.matching.GetBankTransaction(ctx, confirmed.ID)
		s.Require().NoError(err, name)
		s.False(line.CanUndo, name)
		s.Require().NotNil(line.UndoBlockedReason, name)
		s.Contains(*line.UndoBlockedReason, "synced to "+shown[name], "the provider's name as people write it: %s", name)

		_, err = s.matching.Reopen(ctx, confirmed.ID, dto.BankTransactionReasonRequest{Reason: "undo"})
		s.True(ierr.IsVersionConflict(err), "%s: %v", name, err)
		s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, confirmed.ID).ReconciliationStatus, name)
	}
}

// A void refunds the invoice's payments to the wallet; the undo is refused for the void, not for the refund it caused.
func (s *PaymentMatchingSuite) TestUndoAfterAVoidNamesTheVoid() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	confirmed, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)

	// What a void leaves: the invoice voided and its payment refunded to the wallet.
	paid := confirmed.Payments[0]
	inv := s.invoice(ctx, paid.DestinationID)
	inv.InvoiceStatus = types.InvoiceStatusVoided
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))
	s.Require().NoError(s.GetStores().RefundRepo.Create(ctx, &refund.Refund{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_REFUND), PaymentID: lo.ToPtr(paid.ID), InvoiceID: inv.ID,
		Amount: paid.Amount, Currency: paid.Currency, RefundStatus: types.RefundStatusSucceeded, RefundReason: types.RefundReasonOther,
		RefundDestination: types.RefundDestinationWallet, IdempotencyKey: "void-" + inv.ID,
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	line, err := s.matching.GetBankTransaction(ctx, ember.ID)
	s.Require().NoError(err)
	s.False(line.CanUndo)
	s.Contains(lo.FromPtr(line.UndoBlockedReason), "was voided since it was paid")
}

func (s *PaymentMatchingSuite) TestAliasesAreLearnedOnConfirmAndForgottenOnUndo() {
	ctx := s.GetContext()
	csv := "Date,Narration,Payer,Remitter Account,Credit,Currency\n" +
		"2026-11-20,NEFT CR 4471,Willow Media Pvt Ltd,50100999888,6579.00,USD\n" +
		"2026-11-21,NEFT CR 4472,CASH DEPOSIT,,6000.00,USD\n" +
		"2026-11-22,NEFT CR-SBIN0004567-ORCHID ANALYTICS,,,6000.00,USD\n"
	done := s.importData(ctx, "p.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	willow, cash, guessed := done.Rows[0].BankTransactionID, done.Rows[1].BankTransactionID, done.Rows[2].BankTransactionID

	confirm := func(id, customerID, invoiceID string, amount int64) {
		_, err := s.matching.Confirm(ctx, id, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr(customerID), Split: split(0, pays(invoiceID, amount))})
		s.Require().NoError(err)
	}
	confirm(willow, "cust_willow", "inv_MOCK-OD-33-1", 6579)
	confirm(cash, "cust_orchid", "inv_MOCK-CH-15-1", 6000)
	confirm(guessed, "cust_orchid", "inv_MOCK-CH-15-2", 6000)

	s.Equal("50100999888", lo.FromPtr(s.line(ctx, willow).PayerAccount), "the payer account column is read at import")
	s.True(s.line(ctx, guessed).Evidence().PayerGuessed, "a payer name read from the narration stays marked after classification")

	aliases, err := s.matching.ListCustomerAliases(ctx, "", nil)
	s.Require().NoError(err)
	s.Require().Len(aliases.Items, 2, "a generic payer such as CASH DEPOSIT, or a name read from the narration, is never learned")
	values := lo.SliceToMap(aliases.Items, func(a *dto.CustomerAliasResponse) (types.CustomerAliasKind, string) { return a.Kind, a.Value })
	s.Equal(map[types.CustomerAliasKind]string{types.CustomerAliasKindName: "willow media", types.CustomerAliasKindAccount: "50100999888"}, values)
	s.Equal("cust_willow", aliases.Items[0].Customer.ID)
	s.Equal(types.CustomerAliasSourceBankTransaction, lo.FromPtr(aliases.Items[0].SourceType))

	// A later line from the same account under another name resolves to the customer through the account alias.
	next := s.importData(ctx, "p2.csv", []byte("Date,Narration,Payer,Remitter Account,Credit,Currency\n2026-11-25,NEFT CR 9911,WM STUDIOS,50100999888,100.00,USD\n"), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	evidence := s.line(ctx, next.Rows[0].BankTransactionID).Evidence()
	s.Equal("alias", evidence.CustomerSource)
	s.Equal("account 50100999888", evidence.CustomerSignals[0].Detail)

	// The later line confirms the account alias for the same customer: it now holds the alias.
	_, err = s.matching.Confirm(ctx, next.Rows[0].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow"), Split: split(100)})
	s.Require().NoError(err)

	_, err = s.matching.Reopen(ctx, willow, dto.BankTransactionReasonRequest{Reason: "wrong customer"})
	s.Require().NoError(err)
	aliases, err = s.matching.ListCustomerAliases(ctx, "", nil)
	s.Require().NoError(err)
	values = lo.SliceToMap(aliases.Items, func(a *dto.CustomerAliasResponse) (types.CustomerAliasKind, string) { return a.Kind, a.Value })
	s.Equal(map[types.CustomerAliasKind]string{types.CustomerAliasKindName: "wm studios", types.CustomerAliasKindAccount: "50100999888"}, values,
		"undoing a confirmation forgets what only it taught; the account a later confirmation taught again stays")

	_, err = s.matching.Reopen(ctx, next.Rows[0].BankTransactionID, dto.BankTransactionReasonRequest{Reason: "wrong customer"})
	s.Require().NoError(err)
	aliases, err = s.matching.ListCustomerAliases(ctx, "", nil)
	s.Require().NoError(err)
	s.Empty(aliases.Items)
}

// When more customers share the payer's first word than the lookup reads, a namesake may be among those not read: the
// payer's name alone names no one.
func (s *PaymentMatchingSuite) TestPayerNameIsNotTrustedPastTheNamesakeCap() {
	ctx := s.GetContext()
	for i := 0; i <= resolverPayerNamesakes; i++ {
		s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: fmt.Sprintf("cust_zephyr_%04d", i),
			ExternalID: fmt.Sprintf("ext_zephyr_%04d", i), Name: fmt.Sprintf("Zephyr Unit %04d", i), BaseModel: types.GetDefaultBaseModel(ctx)}))
	}
	done := s.importData(ctx, "zephyr.csv", []byte("Date,Narration,Payer,Txn ID,Credit,Currency\n2026-11-20,NEFT CR,ZEPHYR UNIT 0007,TXN-Z-1,500.00,USD\n"),
		dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	line := s.line(ctx, done.Rows[0].BankTransactionID)
	s.Empty(lo.FromPtr(line.SuggestedCustomerID))
	s.Equal(types.MatchClassificationUnknownCustomer, lo.FromPtr(line.Classification))
}

// A payer naming a customer is recognised even when that customer has no invoice a line could pay.
func (s *PaymentMatchingSuite) TestPayerNamingACustomerWithoutOpenInvoices() {
	ctx := s.GetContext()
	tests := []struct {
		name, customerID, customerName, payer string
		invoices                              []types.InvoiceStatus
		want                                  types.MatchClassification
	}{
		{"no invoices at all", "cust_quill", "Quill Studio Pvt Ltd", "QUILL STUDIO", nil, types.MatchClassificationNoMatchingInvoice},
		{"only draft and voided invoices", "cust_hemlock", "Hemlock Studio", "HEMLOCK STUDIO", []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusVoided}, types.MatchClassificationNoMatchingInvoice},
		{"a namesake makes it unclear who paid", "cust_ember_two", "Ember Foods", "EMBER FOODS LTD", nil, types.MatchClassificationUnknownCustomer},
	}
	csv := "Date,Narration,Payer,Txn ID,Credit,Currency\n"
	for i, tt := range tests {
		s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: tt.customerID, ExternalID: "ext_" + tt.customerID, Name: tt.customerName, BaseModel: types.GetDefaultBaseModel(ctx)}))
		for j, status := range tt.invoices {
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{ID: fmt.Sprintf("inv_%s_%d", tt.customerID, j), CustomerID: tt.customerID,
				InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: status, PaymentStatus: types.PaymentStatusPending, Currency: "usd",
				Total: decimal.NewFromInt(500), AmountDue: decimal.NewFromInt(500), AmountRemaining: decimal.NewFromInt(500), BaseModel: types.GetDefaultBaseModel(ctx)}))
		}
		csv += fmt.Sprintf("2026-11-2%d,NEFT CR,%s,TXN-NOINV-%d,500.00,USD\n", i, tt.payer, i)
	}
	done := s.importData(ctx, "noinv.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	for i, tt := range tests {
		line := s.line(ctx, done.Rows[i].BankTransactionID)
		s.Equal(tt.want, lo.FromPtr(line.Classification), tt.name)
		if tt.want == types.MatchClassificationNoMatchingInvoice {
			s.Equal(tt.customerID, lo.FromPtr(line.SuggestedCustomerID), tt.name)
			s.Contains(line.Evidence().Reasons[0], "no open invoice in USD", tt.name)
		}
	}
}

// A suppressed customer is never suggested: not through a learned alias, nor through an invoice the narration names.
func (s *PaymentMatchingSuite) TestSuppressedCustomerIsNeverSuggested() {
	ctx := s.GetContext()
	first := s.importData(ctx, "s1.csv", []byte("Date,Narration,Payer,Remitter Account,Credit,Currency\n2026-11-20,NEFT CR 4471,Willow Media Pvt Ltd,50100999888,100.00,USD\n"), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	_, err := s.matching.Confirm(ctx, first.Rows[0].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow"), Split: split(100)})
	s.Require().NoError(err, "confirming teaches the account alias")

	// Before the suppression a person chose Willow on one line, and the AI named Willow on another.
	earlier := s.importData(ctx, "s0.csv", []byte("Date,Narration,Txn ID,Credit,Currency\n2026-11-21,NEFT CR CHOSEN,TXN-S-1,50.00,USD\n2026-11-22,NEFT CR GUESSED,TXN-S-2,60.00,USD\n"),
		dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	chosen, guessed := earlier.Rows[0].BankTransactionID, earlier.Rows[1].BankTransactionID
	_, err = s.matching.UpdateBankTransaction(ctx, chosen, dto.UpdateBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow")})
	s.Require().NoError(err)
	stored := s.line(ctx, guessed)
	evidence := *stored.Evidence()
	evidence.AI = &types.AIMatchEvidence{CustomerID: "cust_willow", Confidence: 90, Reason: "named in the narration"}
	evidence.AIStatus = types.AIStatusOK
	stored.MatchEvidence = &evidence
	s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, stored))

	willow, err := s.GetStores().CustomerRepo.Get(ctx, "cust_willow")
	s.Require().NoError(err)
	willow.Status = types.StatusSuppressed
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, willow))

	csv := "Date,Narration,Payer,Remitter Account,Credit,Currency\n" +
		"2026-11-25,NEFT CR 9911,WM STUDIOS,50100999888,100.00,USD\n" +
		"2026-11-26,NEFT CR MOCK-OD-33-1,,,6579.00,USD\n"
	done := s.importData(ctx, "s2.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	s.Require().NoError(s.matching.(*paymentMatchingService).classify(ctx, classifyScope{}), "a later run over every pending line")
	ids := []string{chosen, guessed}
	for _, row := range done.Rows {
		ids = append(ids, row.BankTransactionID)
	}
	s.Equal("cust_willow", lo.FromPtr(s.line(ctx, chosen).CustomerID), "the person's choice stays saved")
	for _, id := range ids {
		line := s.line(ctx, id)
		s.NotEqual("cust_willow", lo.FromPtr(line.SuggestedCustomerID), id)
		if ai := line.Evidence().AI; ai != nil {
			s.NotEqual("cust_willow", ai.CustomerID, "a stored AI answer drops the suppressed customer")
		}
		for _, signal := range line.Evidence().CustomerSignals {
			s.NotEqual("cust_willow", signal.CustomerID, "no signal names the suppressed customer")
		}
	}
}

func (s *PaymentMatchingSuite) TestClassifyLeavesPeoplesDecisionsAlone() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)

	hooli := got["HOOLI INC"]
	_, err := s.matching.Ignore(ctx, hooli.ID, dto.BankTransactionReasonRequest{Reason: "not ours"})
	s.Require().NoError(err)
	before := s.line(ctx, hooli.ID)

	ember := got["EMBER FOODS"]
	_, err = s.matching.UpdateBankTransaction(ctx, ember.ID, dto.UpdateBankTransactionRequest{CustomerID: lo.ToPtr("cust_granite")})
	s.Require().NoError(err)

	s.Require().NoError(s.matching.(*paymentMatchingService).classify(ctx, classifyScope{}))
	after := s.line(ctx, hooli.ID)
	s.Equal(before.ClassifiedAt, after.ClassifiedAt, "an ignored line is not classified again")
	s.Equal(types.BankTransactionStatusIgnored, after.ReconciliationStatus)

	line := s.line(ctx, ember.ID)
	s.Equal("cust_granite", lo.FromPtr(line.CustomerID), "classification never changes the person's customer")
	s.Equal("cust_granite", lo.FromPtr(line.SuggestedCustomerID), "a customer a person chose steers the suggestion")
}

// A batch that names no lines confirms at most confirmBatchMax per request and says more are left.
func (s *PaymentMatchingSuite) TestBatchWithoutIDsConfirmsAPageAtATime() {
	ctx := s.GetContext()
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	lines := make([]*bankline.BankTransaction, 0, confirmBatchMax+1)
	for i := 0; i <= confirmBatchMax; i++ {
		lines = append(lines, &bankline.BankTransaction{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_BANK_TRANSACTION), Fingerprint: fmt.Sprintf("fp_page_%d", i),
			Amount: decimal.NewFromInt(10), Currency: "usd", ValueDate: day, Source: types.BankTransactionSourceStatementUpload,
			ReconciliationStatus: types.BankTransactionStatusPending,
			Classification:       lo.ToPtr(types.MatchClassificationExactMatch),
			SuggestedSplit:       split(10),
			EnvironmentID:        types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		})
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, lines))

	dry, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{ReceivedFrom: lo.ToPtr(day), DryRun: true})
	s.Require().NoError(err)
	s.Equal(confirmBatchMax, dry.WouldConfirm, "a dry run counts what one request would confirm")
	s.True(dry.HasMore)
	s.Zero(dry.Confirmed)
	s.Equal([]dto.ConfirmBatchCurrencyTotal{{Currency: "usd", Count: confirmBatchMax, Amount: decimal.NewFromInt(10 * confirmBatchMax)}}, dry.ByCurrency)
	s.Equal(types.BankTransactionStatusPending, s.line(ctx, lines[0].ID).ReconciliationStatus, "a dry run writes nothing")

	first, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{ReceivedFrom: lo.ToPtr(day)})
	s.Require().NoError(err)
	s.Equal(confirmBatchMax, first.Confirmed)
	s.True(first.HasMore)

	second, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{ReceivedFrom: lo.ToPtr(day)})
	s.Require().NoError(err)
	s.Equal(1, second.Confirmed)
	s.False(second.HasMore)
}

func (s *PaymentMatchingSuite) TestBatchConfirmsExactSuggestionsAndSkipsWhatMoved() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)

	// Delta Freight's invoice is voided after classification.
	freight := s.invoice(ctx, "inv_INV-202611-00001")
	freight.InvoiceStatus = types.InvoiceStatusVoided
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, freight))

	_, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{})
	s.True(ierr.IsValidation(err), "a batch needs ids or a date range: %v", err)
	_, err = s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{ReceivedFrom: lo.ToPtr(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)), ReceivedTo: lo.ToPtr(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))})
	s.True(ierr.IsValidation(err), "a range must start before it ends: %v", err)
	emberLine := s.line(ctx, got["EMBER FOODS"].ID)
	edge, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{AutoApply: true, IDs: []string{emberLine.ID}, ReceivedTo: lo.ToPtr(emberLine.ValueDate), DryRun: true})
	s.Require().NoError(err)
	s.Zero(edge.WouldConfirm, "received_to is exclusive, as in the grid")

	batch, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{ReceivedFrom: lo.ToPtr(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))})
	s.Require().NoError(err)
	results := lo.SliceToMap(batch.Items, func(i *dto.ConfirmBatchItem) (string, string) { return i.ID, i.Result })
	s.Equal(batchConfirmed, results[got["EMBER FOODS"].ID])
	s.Equal(batchConfirmed, results[got["COBALT ANALYTICS"].ID])
	s.Equal(batchFailed, results[got["DELTA FREIGHT"].ID], "a voided invoice cannot be paid")
	failed, _ := lo.Find(batch.Items, func(i *dto.ConfirmBatchItem) bool { return i.ID == got["DELTA FREIGHT"].ID })
	s.Require().NotNil(failed)
	s.Equal("Only a finalized invoice can be paid", failed.Error, "the customer-facing hint, not the error's own text")
	s.Equal(2, batch.Confirmed)
	s.NotContains(results, got["DELTA FOODS"].ID, "only exact suggestions are confirmed in a batch")
	s.NotContains(results, got["HOOLI INC"].ID, "an unknown payer in needs review is never confirmed in a batch")
	s.Len(batch.Items, 3, "only the three exact suggestions were tried")
	hooli, err := s.GetStores().BankTransactionRepo.Get(ctx, got["HOOLI INC"].ID)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, hooli.ReconciliationStatus)

	again, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{IDs: []string{got["EMBER FOODS"].ID, got["HOOLI INC"].ID}})
	s.Require().NoError(err)
	s.Equal(1, again.AlreadyConfirmed)
	s.Equal(1, again.Skipped)
}

// The grid holds every bank line, and only bank lines: a payment that arrived without one is not a row. The summary
// counts the lines per currency, under the same filters as the page.
func (s *PaymentMatchingSuite) TestTransactionsListAndSummary() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	at := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
		ID: "pay_gateway_inr", IdempotencyKey: "key_gateway_inr", PaymentMethodType: types.PaymentMethodTypeCard,
		DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_MOCK-FX-Z-INR_OD", PaymentGateway: lo.ToPtr("stripe"),
		Amount: decimal.NewFromInt(4620), Currency: "INR", PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: &at,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	got := s.classifications(ctx)
	_, err := s.matching.Confirm(ctx, got["EMBER FOODS"].ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)

	all, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
	s.Require().NoError(err)
	s.Len(all.Items, 12, "the 12 bank lines; neither the gateway payment nor the confirmed line's payment is a row")
	for _, item := range all.Items {
		s.NotNil(item.BankTransaction)
	}
	for i := 1; i < len(all.Items); i++ {
		s.False(all.Items[i].BankTransaction.ValueDate.After(all.Items[i-1].BankTransaction.ValueDate), "newest money first")
	}
	s.Require().NotNil(all.Summary)
	s.Equal(12, all.Summary.Counts[types.PaymentViewAll])
	s.Equal(1, all.Summary.Counts[types.PaymentViewMatched], "the confirmed line")
	s.Equal(11, all.Summary.Counts[types.PaymentViewNeedsReview], "every pending line, Hooli and the processor payout included")
	s.Len(all.Summary.Counts, 4, "all, needs_review, matched, excluded")

	review, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: types.PaymentViewNeedsReview})
	s.Require().NoError(err)
	s.Len(review.Items, 11)
	s.Contains(lo.Map(review.Items, func(i *dto.TransactionResponse, _ int) string { return i.BankTransaction.ID }), got["HOOLI INC"].ID, "an unknown payer waits for a person too")
	_, err = s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: "unmatched"})
	s.True(ierr.IsValidation(err), "the unmatched view is gone")
	s.Equal([]string{"usd"}, all.Summary.AvailableCurrencies, "the gateway payment's inr is not a line's")
	s.NotContains(all.Summary.MatchedInRange, "inr")
	s.True(decimal.NewFromInt(9065).Equal(all.Summary.MatchedInRange["usd"]))
	s.True(decimal.RequireFromString("110607.37").Equal(all.Summary.UnmatchedCash["usd"]), "every pending usd line: %s", all.Summary.UnmatchedCash["usd"])

	for name, tc := range map[string]struct {
		filter types.TransactionFilter
		want   int
	}{
		"payer":                             {types.TransactionFilter{Q: "hooli"}, 1},
		"reference":                         {types.TransactionFilter{Q: "FED20261123B12"}, 1},
		"customer name":                     {types.TransactionFilter{Q: "nimbus logistics"}, 1},
		"customer name, line only":          {types.TransactionFilter{Q: "Summit Foods"}, 1},
		"suggested invoice number":          {types.TransactionFilter{Q: "MOCK-HD-9-2"}, 1},
		"invoice a payment paid, line only": {types.TransactionFilter{Q: "MOCK-FX-Z-INR_OD"}, 1},
		"a payment's gateway reference":     {types.TransactionFilter{Q: "pay_gateway_inr"}, 0},
		"statement transaction id":          {types.TransactionFilter{Q: "ACH889120331"}, 1},
		"amount with symbol and commas":     {types.TransactionFilter{Q: "$13,743.00"}, 1},
		"amount with a currency code":       {types.TransactionFilter{Q: "USD 13743"}, 1},
		"amount with grouping commas":       {types.TransactionFilter{Q: "13,743"}, 1},
		"amount":                            {types.TransactionFilter{Q: "6551"}, 2},
		"whole amount finds cents":          {types.TransactionFilter{Q: "12450"}, 1},
		"amount with cents":                 {types.TransactionFilter{Q: "12,450.37"}, 1},
		"other cents":                       {types.TransactionFilter{Q: "12450.38"}, 0},
		"customer":                          {types.TransactionFilter{CustomerID: "cust_summit"}, 1},
		"status":                            {types.TransactionFilter{ReconciliationStatus: types.BankTransactionStatusConfirmed}, 1},
		"classification":                    {types.TransactionFilter{Classifications: []types.MatchClassification{types.MatchClassificationExactMatch}}, 3},
		"classifications, comma-separated":  {types.TransactionFilter{Classifications: []types.MatchClassification{"EXACT_MATCH,PARTIAL_PAYMENT"}}, 4},
		"classifications, repeated":         {types.TransactionFilter{Classifications: []types.MatchClassification{types.MatchClassificationExactMatch, types.MatchClassificationPartialPayment}}, 4},
		"range":                             {types.TransactionFilter{ReceivedFrom: lo.ToPtr(time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC))}, 2},
	} {
		filter := tc.filter
		filter.QueryFilter = types.NewNoLimitQueryFilter()
		list, err := s.matching.ListTransactions(ctx, &filter)
		s.Require().NoError(err, name)
		s.Len(list.Items, tc.want, name)
	}

	_, err = s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), View: "nope"})
	s.True(ierr.IsValidation(err))

	inr := s.importData(ctx, "inr.csv", []byte("Date,Narration,Credit,Currency\n2026-11-25,RTGS CR-GRANITE SYSTEMS INC-MOCK-ND-22,5000.00,INR\n"), dto.PaymentImportRequest{BankAccountLabel: "INR Bank"})

	usd, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Currency: "USD", Include: types.TransactionListIncludeSummary})
	s.Require().NoError(err)
	s.Len(usd.Items, 12)
	s.Equal(12, usd.Summary.Counts[types.PaymentViewAll])
	s.Equal([]string{"inr", "usd"}, usd.Summary.AvailableCurrencies, "the picker lists every currency the other filters leave")
	s.NotContains(usd.Summary.UnmatchedCash, "inr", "amounts stay under the currency filter")

	nov := lo.FromPtr(s.line(ctx, got["EMBER FOODS"].ID).FileSHA256)
	byFile, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: []string{nov}, Include: types.TransactionListIncludeSummary})
	s.Require().NoError(err)
	s.Len(byFile.Items, 12, "the file's lines; not the inr file's")
	for _, item := range byFile.Items {
		s.Equal(nov, lo.FromPtr(item.BankTransaction.FileSHA256), "each row names its statement file")
		s.Equal("acme-sandbox-statement-nov-1.csv", lo.FromPtr(item.BankTransaction.FileName))
	}
	s.Equal(12, byFile.Summary.Counts[types.PaymentViewAll])
	s.Equal(1, byFile.Summary.Counts[types.PaymentViewMatched], "the confirmed line")
	s.Equal([]string{"usd"}, byFile.Summary.AvailableCurrencies)
	_, hasINR := byFile.Summary.MatchedInRange["inr"]
	s.False(hasINR, "the inr file is filtered out")
	s.Require().NotNil(byFile.Summary.AutoMatch["usd"])
	s.Equal(1, byFile.Summary.AutoMatch["usd"].ConfirmedByPerson.Count)
	s.Nil(byFile.Summary.AutoMatch["inr"], "the inr file's line is left out")

	for name, files := range map[string][]string{
		"comma-separated": {nov + "," + inr.ContentSHA256},
		"repeated":        {nov, inr.ContentSHA256},
	} {
		both, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), FileSHA256: files, Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err, name)
		s.Len(both.Items, 13, name)
		s.Equal(13, both.Summary.Counts[types.PaymentViewAll], name)
	}
}

// The import history lists each statement file newest first, with its line counts, within the caller's tenant.
func (s *PaymentMatchingSuite) TestImportHistory() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	_, err := s.matching.Confirm(ctx, s.classifications(ctx)["EMBER FOODS"].ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	inr := s.importData(ctx, "inr.csv", []byte("Date,Narration,Credit,Currency\n2026-11-25,RTGS CR-GRANITE SYSTEMS INC-MOCK-ND-22,5000.00,INR\n"), dto.PaymentImportRequest{BankAccountLabel: "INR Bank"})

	imports, err := s.imports.ListImports(ctx, types.NewDefaultQueryFilter())
	s.Require().NoError(err)
	s.Equal(2, imports.Pagination.Total)
	s.Require().Len(imports.Items, 2)
	s.Equal("inr.csv", imports.Items[0].FileName, "newest import first")
	s.Equal(inr.ContentSHA256, imports.Items[0].ContentSHA256)
	s.Equal(1, imports.Items[0].Lines)
	s.Equal(1, imports.Items[0].Pending)
	s.Equal([]string{"inr"}, imports.Items[0].Currencies)
	s.Equal("acme-sandbox-statement-nov-1.csv", imports.Items[1].FileName)
	s.Equal(12, imports.Items[1].Lines)
	s.Equal(11, imports.Items[1].Pending, "the confirmed line is not pending")
	s.Equal([]string{"usd"}, imports.Items[1].Currencies)

	page, err := s.imports.ListImports(ctx, &types.QueryFilter{Limit: lo.ToPtr(1), Offset: lo.ToPtr(1)})
	s.Require().NoError(err)
	s.Equal(2, page.Pagination.Total)
	s.Require().Len(page.Items, 1)
	s.Equal(imports.Items[1].ContentSHA256, page.Items[0].ContentSHA256)

	other, err := s.imports.ListImports(context.WithValue(ctx, types.CtxTenantID, "tenant_other"), types.NewDefaultQueryFilter())
	s.Require().NoError(err)
	s.Empty(other.Items, "another tenant sees none of these files")
	s.Zero(other.Pagination.Total)
}

// An invoice's candidates are the lines naming it in its currency; a refund at its amount and purchased credit are not.
func (s *PaymentMatchingSuite) TestInvoiceCandidates() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	s.importData(ctx, "inr.csv", []byte("Date,Narration,Credit,Currency\n2026-11-25,RTGS CR-GRANITE SYSTEMS INC-MOCK-ND-22,5000.00,INR\n"), dto.PaymentImportRequest{BankAccountLabel: "INR Bank"})

	candidates, err := s.matching.InvoiceCandidates(ctx, "inv_MOCK-ND-22")
	s.Require().NoError(err)
	s.Require().Len(candidates.Items, 1, "only the line naming the invoice in its currency; unrelated unknown payers stay out")
	s.Equal("GRANITE SYSTEMS INC", lo.FromPtr(candidates.Items[0].BankTransaction.PayerName))
	s.True(decimal.NewFromInt(5000).Equal(candidates.Items[0].AmountToApply))

	// A tax refund at the invoice's exact amount is not a customer paying it.
	owed := s.invoice(ctx, "inv_MOCK-ND-22").AmountRemaining.StringFixed(2)
	s.importData(ctx, "refund.csv", []byte("Date,Narration,Txn ID,Credit,Currency\n2026-11-25,ITD TAX REFUND,TXN-TAX-1,"+owed+",USD\n"), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	candidates, err = s.matching.InvoiceCandidates(ctx, "inv_MOCK-ND-22")
	s.Require().NoError(err)
	s.Len(candidates.Items, 1, "the tax refund is not offered")

	// Purchased credit is paid through its checkout, so no bank line is offered for it.
	credit := s.invoice(ctx, "inv_MOCK-ND-22")
	credit.Metadata = types.Metadata{"wallet_transaction_id": "wtx_purchase"}
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, credit))
	candidates, err = s.matching.InvoiceCandidates(ctx, "inv_MOCK-ND-22")
	s.Require().NoError(err)
	s.Empty(candidates.Items)
}

func (s *PaymentMatchingSuite) TestRequestValidation() {
	ctx := s.GetContext()
	_, err := s.matching.Ignore(ctx, "btxn_any", dto.BankTransactionReasonRequest{Reason: strings.Repeat("x", 1001)})
	s.True(ierr.IsValidation(err), "%v", err)
	_, err = s.imports.Commit(ctx, upload("a.csv", []byte("Date,Narration,Credit\n"), dto.PaymentImportRequest{BankAccountLabel: strings.Repeat("x", 256)}))
	s.True(ierr.IsValidation(err), "%v", err)
	_, err = s.matching.MarkDuplicate(ctx, "btxn_any", dto.MarkDuplicateRequest{DuplicateOfID: "btxn_any"})
	s.True(ierr.IsValidation(err), "%v", err)

	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	first, second := got["EMBER FOODS"].ID, got["HOOLI INC"].ID
	marked, err := s.matching.MarkDuplicate(ctx, first, dto.MarkDuplicateRequest{DuplicateOfID: second})
	s.Require().NoError(err)
	s.Require().NotNil(marked.Ignore, "a duplicate says who set it aside and when, as an ignore does")
	s.Empty(marked.Ignore.Reason)
	s.NotNil(marked.Ignore.At)
	_, err = s.matching.MarkDuplicate(ctx, second, dto.MarkDuplicateRequest{DuplicateOfID: first})
	s.True(ierr.IsValidation(err), "two lines never duplicate each other: %v", err)
}

func (s *PaymentMatchingSuite) TestRematchAfterAnInvoiceChangeIsScopedToItsCustomer() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	ember, hooli := got["EMBER FOODS"].Match.ClassifiedAt, got["HOOLI INC"].Match.ClassifiedAt

	s.Require().NoError(s.matching.RematchCustomers(ctx, []string{"cust_ember"}))

	s.True(s.line(ctx, got["EMBER FOODS"].ID).ClassifiedAt.After(*ember), "the customer's lines are classified again")

	// A line its import has not classified yet is left to the import, which asks the AI first.
	waiting := s.line(ctx, got["EMBER FOODS"].ID)
	reset, err := s.GetStores().BankTransactionRepo.ResetSuggestion(ctx, waiting, lo.FromPtr(waiting.ClassificationVersion))
	s.Require().NoError(err)
	s.Require().True(reset)
	s.Require().NoError(s.matching.RematchCustomers(ctx, []string{"cust_ember"}))
	s.Nil(s.line(ctx, waiting.ID).Classification, "the rematch leaves the unclassified line to its import")
	line := s.line(ctx, got["HOOLI INC"].ID)
	s.Equal(*hooli, *line.ClassifiedAt, "lines of other customers are left alone")
	s.Equal(types.MatchClassificationUnknownCustomer, *line.Classification)

	// A customer-scoped run still sees a namesake outside its scope: the payer name no longer names Juniper.
	juniper := s.line(ctx, got["JUNIPER ENERGY PVT LTD"].ID)
	s.Equal("cust_juniper", lo.FromPtr(juniper.SuggestedCustomerID))
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cust_juniper_twin", ExternalID: "ext_cust_juniper_twin", Name: "Juniper Energy Pvt Ltd", BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	matching := s.matching.(*paymentMatchingService)
	err = matching.classify(ctx, classifyScope{customerIDs: []string{"cust_juniper"}})
	s.Require().NoError(err)
	again := s.line(ctx, juniper.ID)
	s.NotEqual("cust_juniper", lo.FromPtr(again.SuggestedCustomerID), "the old Juniper suggestion is withdrawn, not left to confirm")
	s.Nil(again.SuggestedSplit, "nor its split")
	s.Nil(again.CustomerID, "no person's choice is made for them")
}

// A customer-scoped run cannot see the other customers' invoices a narration names: such a line is matched against
// the whole environment, so naming two customers' invoices stays unclear instead of an exact match for one of them.
func (s *PaymentMatchingSuite) TestScopedRunSeesInvoicesOfOtherCustomersTheNarrationNames() {
	ctx := s.GetContext()
	ember := s.invoice(ctx, "inv_MOCK-ND-45")
	maple := s.invoice(ctx, "inv_MOCK-OD-46-1")
	s.Require().NotEqual(ember.CustomerID, maple.CustomerID)
	csv := fmt.Sprintf("Date,Narration,Txn ID,Credit,Currency\n2026-11-20,NEFT CR %s %s,TXN-TWO-1,%s,USD\n",
		lo.FromPtr(ember.InvoiceNumber), lo.FromPtr(maple.InvoiceNumber), ember.AmountRemaining.StringFixed(2))
	done := s.importData(ctx, "two.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Payer Bank"})
	line := s.line(ctx, done.Rows[0].BankTransactionID)
	s.Require().NotEqual(types.MatchClassificationExactMatch, lo.FromPtr(line.Classification), "an unscoped run sees both customers")

	s.Require().NoError(s.matching.RematchCustomers(ctx, []string{ember.CustomerID}))
	line = s.line(ctx, done.Rows[0].BankTransactionID)
	s.NotEqual(types.MatchClassificationExactMatch, lo.FromPtr(line.Classification), "the scoped rematch does not pay one customer's invoice")
	s.Empty(s.payments(ctx), "nothing is auto-applied")
}

func (s *PaymentMatchingSuite) TestPreviewNeverFailsOnColumnsItCannotMap() {
	ctx := s.GetContext()
	csv := "When,What,Money\n2026-11-20,WIRE IN HOOLI INC,2000.00\n2026-11-21,WIRE IN GLOBEX CORP,1500.00\n"

	_, err := s.imports.Preview(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{}))
	s.True(ierr.IsValidation(err), "a statement with no account needs the person to choose one: %v", err)

	preview, err := s.imports.Preview(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Ops"}))
	s.Require().NoError(err, "a table whose columns cannot be detected still previews")
	s.Equal(types.PaymentImportStatusPreviewed, preview.Status)
	s.Equal([]string{"When", "What", "Money"}, preview.Headers)
	s.Equal([][]string{{"2026-11-20", "WIRE IN HOOLI INC", "2000.00"}, {"2026-11-21", "WIRE IN GLOBEX CORP", "1500.00"}}, preview.SampleRows)
	s.Equal([]types.StatementColumn{types.StatementColumnDate, types.StatementColumnNarration, types.StatementColumnAmount}, preview.MissingColumns)
	s.Equal(map[string]int{"UNPARSEABLE": 2}, preview.Summary)
	s.Contains(preview.Rows[0].Error, "map the date, narration, amount column first")
	s.Equal(0, lo.FromPtr(preview.HeaderRowIndex))
	s.Equal(types.BankAccountSourceNone, preview.DetectedBankAccount.Source)
	s.Equal(types.DetectedCurrency{Value: "usd", Source: types.CurrencySourceDefault}, *preview.DetectedCurrency, "the environment's most used invoice currency")

	_, err = s.imports.Commit(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Ops"}))
	s.True(ierr.IsValidation(err), "commit enforces the mapping: %v", err)

	mapping := types.StatementMapping{"date": "When", "narration": "What", "amount": "Money"}
	mapped, err := s.imports.Preview(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{Mapping: mapping, BankAccountLabel: "Ops"}))
	s.Require().NoError(err)
	s.Empty(mapped.MissingColumns)
	s.Equal(map[string]int{"NEW": 2}, mapped.Summary)

	_, err = s.imports.Commit(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{Mapping: mapping}))
	s.True(ierr.IsValidation(err), "no account detected and none given: %v", err)
	done, err := s.imports.Commit(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{Mapping: mapping, BankAccountLabel: "Ops"}))
	s.Require().NoError(err)
	s.Equal(types.PaymentImportStatusCommitted, done.Status)
	s.Equal(2, done.Summary["created"])

	// The account remembers the mapping it was committed with, for a file with the same columns.
	next, err := s.imports.Preview(ctx, upload("december.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Ops"}))
	s.Require().NoError(err)
	s.Equal(mapping, next.Mapping)
	s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, next.Summary)

	// The same columns in another case: the saved mapping points at this file's header names.
	upper, err := s.imports.Preview(ctx, upload("december.csv", []byte(strings.Replace(csv, "When,What,Money", "WHEN,WHAT,MONEY", 1)), dto.PaymentImportRequest{BankAccountLabel: "Ops"}))
	s.Require().NoError(err)
	s.Equal(types.StatementMapping{"date": "WHEN", "narration": "WHAT", "amount": "MONEY"}, upper.Mapping)
	s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, upper.Summary)
}

func (s *PaymentMatchingSuite) TestImportReadsTheAccountAndCurrencyFromTheStatement() {
	ctx := s.GetContext()
	csv := "HDFC BANK Ltd.\nAccount No :50100123456789,,IFSC : HDFC0001234\nCurrency : INR\n\n" +
		"Date,Narration,Chq./Ref.No.,Value Dt,Withdrawal Amt.,Deposit Amt.,Closing Balance\n" +
		"20/11/26,NEFT CR-EMBER FOODS-MOCK-ND-45,UTR1,20/11/26,,9065.00,259065.00\n" +
		"21/11/26,IMPS CR JUNIPER ENERGY PVT LTD,IMPS1,21/11/26,,7035.00,266100.00\n"

	first, err := s.imports.Preview(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{}))
	s.Require().NoError(err)
	s.Equal(&types.DetectedBankAccount{Label: "HDFC Bank XXXX6789", AccountNumberMasked: "XXXX6789", BankName: "HDFC Bank", Source: types.BankAccountSourceStatement, Number: "50100123456789"}, first.DetectedBankAccount)
	s.Equal("HDFC Bank XXXX6789", lo.FromPtr(first.BankAccountLabel))
	s.Equal(types.DetectedCurrency{Value: "inr", Source: types.CurrencySourceHeader}, *first.DetectedCurrency)
	s.Equal(3, lo.FromPtr(first.HeaderRowIndex), "zero-based among the file's rows; CSV readers drop empty lines")
	s.Equal(types.StatementDateOrderSourceDetected, lo.FromPtr(first.DateOrderSource))
	s.Empty(first.MissingColumns)

	committed, err := s.imports.Commit(ctx, upload("statement.csv", []byte(csv), dto.PaymentImportRequest{}))
	s.Require().NoError(err)
	s.Equal(2, committed.Summary["created"])
	s.Equal("inr", committed.Rows[0].Currency)

	// The same statement again, under another label: the account number ties it to the saved account and dedupes it.
	again, err := s.imports.Preview(ctx, upload("Nov statement (1).csv", []byte(csv), dto.PaymentImportRequest{}))
	s.Require().NoError(err)
	s.True(again.DetectedBankAccount.KnownAccount, "matched to the saved account by its number")
	s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, again.Summary)

	// Another account ending in the same four digits is a different account.
	twin, err := s.imports.Preview(ctx, upload("statement.csv", []byte(strings.Replace(csv, "50100123456789", "99900123456789", 1)), dto.PaymentImportRequest{}))
	s.Require().NoError(err)
	s.Equal("HDFC Bank XXXX6789", lo.FromPtr(twin.BankAccountLabel))
	s.False(twin.DetectedBankAccount.KnownAccount)
	s.Equal(map[string]int{"NEW": 2}, twin.Summary)

	relabelled, err := s.imports.Preview(ctx, upload("Nov statement (1).csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Ops current account"}))
	s.Require().NoError(err)
	s.Equal("Ops current account", lo.FromPtr(relabelled.BankAccountLabel))
	s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, relabelled.Summary, "the masked number, not the label, keys the fingerprint")
}

// A statement that names no account number is imported under the account the person chooses, which keeps its
// lines deduplicated when the file is renamed; a chosen account wins over the one the statement names.
func (s *PaymentMatchingSuite) TestImportUnderTheChosenAccount() {
	ctx := s.GetContext()
	csv := "Date,Narration,Txn ID,Credit,Currency\n" +
		"2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,CH-1,9065.00,USD\n" +
		"2026-11-21,IMPS CR JUNIPER ENERGY PVT LTD,CH-2,7035.00,USD\n"

	_, err := s.imports.Preview(ctx, upload("open invoices 2026 12 09.csv", []byte(csv), dto.PaymentImportRequest{}))
	s.True(ierr.IsValidation(err), "the file name's words are not an account: %v", err)
	_, err = s.imports.Commit(ctx, upload("open invoices 2026 12 09.csv", []byte(csv), dto.PaymentImportRequest{}))
	s.True(ierr.IsValidation(err), "%v", err)

	first, err := s.imports.Commit(ctx, upload("open invoices 2026 12 09.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
	s.Require().NoError(err)
	s.Equal(2, first.Summary["created"])
	s.True(first.BankAccountChosen)

	s.Run("a renamed file under the chosen account is already imported", func() {
		again, err := s.imports.Preview(ctx, upload("Copy of open invoices.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "ops CURRENT"}))
		s.Require().NoError(err)
		s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, again.Summary)
		s.True(again.BankAccountChosen)
		s.Equal("ops CURRENT", lo.FromPtr(again.BankAccountLabel), "the person's choice is the account in use")
		s.True(again.DetectedBankAccount.KnownAccount)
		s.Equal(types.BankAccountSourceNone, again.DetectedBankAccount.Source)
		s.Equal([]types.KnownBankAccount{{Label: "Ops current", Currency: "usd"}}, again.KnownAccounts)
	})

	s.Run("the same transaction id with another amount is a conflict", func() {
		changed := strings.Replace(csv, "7035.00", "7036.00", 1)
		conflict, err := s.imports.Preview(ctx, upload("renamed.csv", []byte(changed), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
		s.Require().NoError(err)
		s.Equal(map[string]int{"ALREADY_IMPORTED": 1, "CONFLICT": 1}, conflict.Summary)
	})

	s.Run("a chosen account wins over the account number the statement names", func() {
		named := "HDFC BANK Ltd.\nAccount No :50100123456789,,IFSC : HDFC0001234\n\n" + csv
		preview, err := s.imports.Preview(ctx, upload("hdfc.csv", []byte(named), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
		s.Require().NoError(err)
		s.Equal("Ops current", lo.FromPtr(preview.BankAccountLabel))
		s.True(preview.BankAccountChosen)
		s.Equal("XXXX6789", preview.DetectedBankAccount.AccountNumberMasked, "what the statement said is still shown")
		s.Equal(map[string]int{"ALREADY_IMPORTED": 2}, preview.Summary, "deduplicated under the chosen account")

		detected, err := s.imports.Preview(ctx, upload("hdfc.csv", []byte(named), dto.PaymentImportRequest{}))
		s.Require().NoError(err)
		s.False(detected.BankAccountChosen)
		s.Equal("HDFC Bank XXXX6789", lo.FromPtr(detected.BankAccountLabel))
		s.Equal(map[string]int{"NEW": 2}, detected.Summary, "without a choice, the account number is another account")
	})

	s.Run("the chosen account keeps its bank and number when a statement names another", func() {
		hdfc := "HDFC BANK Ltd.\nAccount No :50100123456789,,IFSC : HDFC0001234\n\n" + strings.ReplaceAll(csv, "CH-", "HD-")
		_, err := s.imports.Commit(ctx, upload("hdfc-ops.csv", []byte(hdfc), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
		s.Require().NoError(err)
		icici := "ICICI BANK\nAccount Number: 001234567890\n\n" + strings.ReplaceAll(csv, "CH-", "IC-")
		committed, err := s.imports.Commit(ctx, upload("icici-ops.csv", []byte(icici), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
		s.Require().NoError(err)
		s.Equal("XXXX7890", committed.DetectedBankAccount.AccountNumberMasked, "the statement names another account")
		after, err := s.imports.Preview(ctx, upload("icici-ops.csv", []byte(icici), dto.PaymentImportRequest{BankAccountLabel: "Ops current"}))
		s.Require().NoError(err)
		ops, _ := lo.Find(after.KnownAccounts, func(a types.KnownBankAccount) bool { return a.Label == "Ops current" })
		s.Equal("XXXX6789", ops.AccountNumberMasked)
	})

	s.Run("an account column the person mapped names the account", func() {
		ledger := "Date,Narration,Settlement Ledger,Credit,Currency\n2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,50100999988887777,9065.00,USD\n"
		mapping := types.StatementMapping{types.StatementColumnDate: "Date", types.StatementColumnNarration: "Narration",
			types.StatementColumnCredit: "Credit", types.StatementColumnCurrency: "Currency", types.StatementColumnAccount: "Settlement Ledger"}
		preview, err := s.imports.Preview(ctx, upload("ledger.csv", []byte(ledger), dto.PaymentImportRequest{Mapping: mapping}))
		s.Require().NoError(err)
		s.Equal("XXXX7777", preview.DetectedBankAccount.AccountNumberMasked)
	})
}

// A legacy binary .xls is refused with a hint to save it as .xlsx or CSV; the console converts it before upload.
func (s *PaymentMatchingSuite) TestImportOfALegacyXLSIsRefused() {
	ctx := s.GetContext()
	legacy := append(append([]byte{}, ole2Magic...), make([]byte, 504)...)
	_, err := s.imports.Preview(ctx, upload("hdfc.xls", legacy, dto.PaymentImportRequest{}))
	s.True(ierr.IsValidation(err), "%v", err)
	s.Equal("This is an old Excel (.xls) file. Open it in Excel, save it as .xlsx or CSV, and upload that.", cerrors.FlattenHints(err))
}

// fakePayerMatcher answers the AI customer matcher's questions from a table, counting the calls.
type fakePayerMatcher struct {
	answers    map[string]*customermatch.MatchResult
	calls      int
	configured bool
	mu         sync.Mutex
}

func (f *fakePayerMatcher) IsConfigured() bool { return f.configured }

func (f *fakePayerMatcher) Match(_ context.Context, req *customermatch.MatchRequest, _ customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if req.Subject != customermatch.MatchSubjectPayment {
		return nil, ierr.NewError("wrong subject").Mark(ierr.ErrInternal)
	}
	if answer, ok := f.answers[req.LegalName]; ok {
		return answer, nil
	}
	return &customermatch.MatchResult{Candidates: []customermatch.Candidate{}}, nil
}

func (s *PaymentMatchingSuite) TestAIReadsEveryRowAndOnlySuggestsTheCustomer() { //lint:ignore CL003 later steps rely on the AI cache and budget the first run filled
	ctx := s.GetContext()
	csv := "Date,Narration,Payer,Credit,Currency\n" +
		"2026-11-20,NEFT CR 1,ORCHID ANLYTCS,5000.00,USD\n" +
		"2026-11-21,NEFT CR 2,ORCHID ANLYTCS,5100.00,USD\n" +
		"2026-11-22,NEFT CR 3,MADE UP CO,1111.00,USD\n" +
		"2026-11-23,NEFT CR 4,EMBER FDS,2222.00,USD\n" +
		"2026-11-24,NEFT CR 5,ORCHID ANLYTCS,6000.00,USD\n"
	done := s.importData(ctx, "ai.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "AI Bank"})
	orchid1, orchid2, madeUp, ember, orchidExact := done.Rows[0].BankTransactionID, done.Rows[1].BankTransactionID, done.Rows[2].BankTransactionID, done.Rows[3].BankTransactionID, done.Rows[4].BankTransactionID

	fake := &fakePayerMatcher{configured: true, answers: map[string]*customermatch.MatchResult{
		"ORCHID ANLYTCS": {BestCustomerID: "cust_orchid", Model: "fake/model", Candidates: []customermatch.Candidate{
			{CustomerID: "cust_orchid", Confidence: 88, Evidence: []string{customermatch.EvidenceNameVariant}, Reason: "abbreviated Orchid Analytics"},
		}},
		// An id the directory does not know is never used.
		"MADE UP CO": {BestCustomerID: "cust_invented", Model: "fake/model", Candidates: []customermatch.Candidate{{CustomerID: "cust_invented", Confidence: 99}}},
		// Too unsure to suggest.
		"EMBER FDS": {BestCustomerID: "cust_ember", Model: "fake/model", Candidates: []customermatch.Candidate{{CustomerID: "cust_ember", Confidence: 30}}},
	}}
	cfg := *s.GetConfig()
	cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true, PaymentCallsPerHour: 10, PaymentCostUSDPerDay: 1}
	params := s.serviceParams
	params.Config = &cfg
	matching := NewPaymentMatchingService(params, fake).(*paymentMatchingService)
	all := []string{orchid1, orchid2, madeUp, ember, orchidExact}

	err := matching.classify(ctx, classifyScope{lineIDs: all, useAI: true})
	s.Require().NoError(err)
	s.Equal(5, fake.calls, "the AI reads every row, one call each")

	rec, err := s.GetStores().BankTransactionRepo.Get(ctx, orchid1)
	s.Require().NoError(err)
	s.Equal("cust_orchid", lo.FromPtr(rec.SuggestedCustomerID))
	s.Equal(types.MatchClassificationPartialPayment, *rec.Classification, "the customer's oldest open invoice owes more")
	s.Equal("ai", rec.MatchEvidence.CustomerSource)
	s.Equal([]types.CustomerSignal{{Source: "ai", CustomerID: "cust_orchid", CustomerName: "Orchid Analytics", Detail: "abbreviated Orchid Analytics"}}, rec.MatchEvidence.CustomerSignals)
	s.Equal(types.AIStatusOK, rec.MatchEvidence.AIStatus)
	s.Equal(&types.AIMatchEvidence{CustomerID: "cust_orchid", Confidence: 88, Reason: "abbreviated Orchid Analytics",
		MatchedOn: []string{customermatch.EvidenceNameVariant}, Model: "fake/model", PromptVersion: customermatch.PaymentPromptVersion}, rec.MatchEvidence.AI)

	rec, err = s.GetStores().BankTransactionRepo.Get(ctx, orchidExact)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationLikelyMatch, *rec.Classification, "an AI customer with an exact amount is only likely")
	s.Equal([]string{"inv_MOCK-CH-15-1"}, lo.Map(rec.Evidence().Candidates, func(c types.MatchCandidate, _ int) string { return c.InvoiceID }))

	s.Nil(s.line(ctx, orchid1).CustomerID, "the AI only suggests; nothing is chosen")
	s.Empty(s.payments(ctx), "nor applied")

	for _, id := range []string{madeUp, ember} {
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(types.MatchClassificationUnknownCustomer, *rec.Classification, id)
		s.Empty(rec.Evidence().Candidates, "an unknown customer has no invoice candidates")
		s.Empty(rec.MatchEvidence.CustomerSignals, id)
		s.Nil(rec.MatchEvidence.AI, id)
	}

	s.Run("a later run without the AI reuses its stored answer", func() {
		fake.calls = 0
		err := matching.classify(ctx, classifyScope{lineIDs: []string{orchid1}})
		s.Require().NoError(err)
		s.Equal(0, fake.calls)
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, orchid1)
		s.Require().NoError(err)
		s.Equal("cust_orchid", lo.FromPtr(rec.SuggestedCustomerID))
		s.Equal("ai", rec.MatchEvidence.CustomerSource)
	})

	s.Run("rows over the hourly allowance are classified by rules only, which ai_status says", func() {
		cfg.CustomerMatch.PaymentCallsPerHour = 1
		err := NewPaymentMatchingService(params, &fakePayerMatcher{configured: true}).(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{madeUp, ember}, useAI: true})
		s.Require().NoError(err)
		statuses := []types.AIStatus{}
		for _, id := range []string{madeUp, ember} {
			rec, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
			s.Require().NoError(err)
			statuses = append(statuses, rec.MatchEvidence.AIStatus)
			s.NotContains(rec.MatchEvidence.Reasons, "AI unavailable; customer found by rules only", "ai_status carries it, not reasons")
		}
		s.ElementsMatch([]types.AIStatus{types.AIStatusOK, types.AIStatusSkippedBudget}, statuses)
	})

	s.Run("a failing AI is retried, then the row falls back to rules only", func() {
		cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 1}
		failing := &failingMatcher{err: ierr.NewError("provider down").Mark(ierr.ErrHTTPClient)}
		err := NewPaymentMatchingService(params, failing).(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{orchid2}, useAI: true})
		s.Require().NoError(err, "a failed AI call never fails the run")
		s.Equal(2, failing.calls, "one try and one retry")
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, orchid2)
		s.Require().NoError(err)
		s.Equal(types.AIStatusFailed, rec.MatchEvidence.AIStatus)
		s.Equal(types.MatchClassificationUnknownCustomer, lo.FromPtr(rec.Classification))
		s.Equal([]string{"no customer recognised from the payer, its account or the narration"}, rec.MatchEvidence.Reasons, "the real reason, and only it")

		failing = &failingMatcher{err: context.DeadlineExceeded}
		err = NewPaymentMatchingService(params, failing).(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{orchid2}, useAI: true})
		s.Require().NoError(err)
		rec, err = s.GetStores().BankTransactionRepo.Get(ctx, orchid2)
		s.Require().NoError(err)
		s.Equal(types.AIStatusTimedOut, rec.MatchEvidence.AIStatus)
	})

	s.Run("without a configured model classification still runs", func() {
		err := NewPaymentMatchingService(params, &fakePayerMatcher{configured: false}).(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{madeUp}, useAI: true})
		s.Require().NoError(err)
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, madeUp)
		s.Require().NoError(err)
		s.Equal(types.AIStatusNotConfigured, rec.MatchEvidence.AIStatus)
	})
}

// failingMatcher fails every call with err, counting them.
type failingMatcher struct {
	err   error
	calls int
	mu    sync.Mutex
}

func (f *failingMatcher) IsConfigured() bool { return true }

func (f *failingMatcher) Match(context.Context, *customermatch.MatchRequest, customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return nil, f.err
}

// readingMatcher answers every payment with the same extraction, remembering the last request.
type readingMatcher struct {
	result *customermatch.MatchResult
	last   *customermatch.MatchRequest
	mu     sync.Mutex
}

func (f *readingMatcher) IsConfigured() bool { return true }

func (f *readingMatcher) Match(_ context.Context, req *customermatch.MatchRequest, _ customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = req
	return f.result, nil
}

// The AI's invoice references feed the invoice stage's first rule; it never picks an invoice itself.
func (s *PaymentMatchingSuite) TestAIReferencesFeedTheInvoiceStage() {
	ctx := s.GetContext()
	// Willow is recognised by name and owes exactly 8800 on two invoices, so the amount alone cannot choose.
	for _, number := range []string{"MOCK-WM-TIE-1", "MOCK-WM-TIE-2"} {
		s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
			ID: "inv_" + number, CustomerID: "cust_willow", InvoiceNumber: lo.ToPtr(number),
			InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
			Currency: "usd", Total: decimal.NewFromInt(8800), AmountDue: decimal.NewFromInt(8800), AmountRemaining: decimal.NewFromInt(8800),
			DueDate: lo.ToPtr(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)), BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	csv := "Date,Narration,Payer,Credit,Currency\n2026-11-20,NEFT CR WILLOW MEDIA OCTOBER SERVICES,WILLOW MEDIA,8800.00,USD\n"
	done := s.importData(ctx, "tie.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Tie Bank"})
	lineID := done.Rows[0].BankTransactionID
	rec, err := s.GetStores().BankTransactionRepo.Get(ctx, lineID)
	s.Require().NoError(err)
	s.Require().Equal(types.MatchClassificationAmbiguousMatch, *rec.Classification, "two Willow invoices owe exactly 8800")

	classify := func(references ...string) (*bankline.BankTransaction, *readingMatcher) {
		fake := &readingMatcher{result: &customermatch.MatchResult{Model: "fake/model", Candidates: []customermatch.Candidate{},
			Extracted: &customermatch.PaymentExtraction{PayerName: lo.ToPtr("WILLOW MEDIA"), InvoiceReferences: references}}}
		cfg := *s.GetConfig()
		cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true}
		params := s.serviceParams
		params.Config = &cfg
		err := NewPaymentMatchingService(params, fake).(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{lineID}, useAI: true})
		s.Require().NoError(err)
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, lineID)
		s.Require().NoError(err)
		return rec, fake
	}

	s.Run("an invoice number the AI read settles the tie, as a likely match", func() {
		rec, fake := classify("MOCK-WM-TIE-2")
		s.Empty(fake.last.KnownCustomerID, "a customer found by name is still asked about")
		s.Equal(types.MatchClassificationLikelyMatch, *rec.Classification)
		s.Equal(types.MatchRuleReference, rec.Evidence().RuleFired)
		s.Equal([]string{"inv_MOCK-WM-TIE-2"}, lo.Map(rec.Evidence().Candidates, func(c types.MatchCandidate, _ int) string { return c.InvoiceID }))
		s.Equal("8800", rec.Evidence().Candidates[0].AmountToApply)
		s.Empty(s.payments(ctx), "the AI never applies")
	})

	s.Run("an invoice number that is not the customer's leaves the tie for a person", func() {
		rec, _ := classify("MOCK-NOT-REAL")
		s.Equal(types.MatchClassificationAmbiguousMatch, *rec.Classification)
		s.Len(rec.Evidence().Candidates, 2)
	})
}

func (s *PaymentMatchingSuite) TestCustomerSearchByNameEmailOrExternalID() {
	ctx := s.GetContext()
	svc := service.NewCustomerService(s.serviceParams)
	for _, q := range []string{"willow", "ext_cust_willow", "WILLOW MEDIA"} {
		resp, err := svc.GetCustomers(ctx, &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), Search: q})
		s.Require().NoError(err, q)
		s.Require().Len(resp.Items, 1, q)
		s.Equal("cust_willow", resp.Items[0].Customer.ID, q)
	}
	resp, err := svc.GetCustomers(ctx, &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), Search: "energy"})
	s.Require().NoError(err)
	s.Len(resp.Items, 4, "Iris, Juniper, Maple and Oak Energy")
}

func TestAssistKeyTellsPaymentsFromOnePayerApart(t *testing.T) {
	m := &payerMatcher{}
	base := paymentAssist{payerName: "LINDQVIST STUDIO", narration: "NEFT CR INV-101", amount: "500", currency: "usd"}
	for name, other := range map[string]paymentAssist{
		"another narration": {payerName: base.payerName, narration: "NEFT CR INV-202", amount: base.amount, currency: base.currency},
		"another amount":    {payerName: base.payerName, narration: base.narration, amount: "750", currency: base.currency},
	} {
		require.NotEqual(t, m.assistKey(base.payerName, base), m.assistKey(other.payerName, other), name)
	}
	require.Equal(t, m.assistKey(base.payerName, base), m.assistKey(base.payerName, base), "the same question shares its answer")
}

// fixedDirectory knows only the customers listed.
type fixedDirectory struct {
	customermatch.CustomerDirectory
	ids map[string]bool
}

func (d fixedDirectory) Get(_ context.Context, id string) (*customermatch.CustomerRecord, error) {
	if !d.ids[id] {
		return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
	}
	return &customermatch.CustomerRecord{ID: id}, nil
}

// Each provider attempt is charged to the hourly allowance; retries can be turned off; a deadline that passes while
// waiting to retry is a timeout.
func TestPayerMatcherAttempts(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")
	providerDown := ierr.NewError("provider down").Mark(ierr.ErrHTTPClient)
	req := paymentAssist{payerName: "ACME", narration: "NEFT CR ACME", amount: "10", currency: "usd"}
	tests := []struct {
		name      string
		cfg       config.CustomerMatchConfig
		timeout   time.Duration
		err       error
		wantCalls int
		want      types.AIStatus
	}{
		{"retries 0 tries once", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 0}, 0, providerDown, 1, types.AIStatusFailed},
		{"a retry needs allowance left", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 2, PaymentCallsPerHour: 1}, 0, providerDown, 1, types.AIStatusFailed},
		{"a deadline passing during the backoff is a timeout", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 2}, 50 * time.Millisecond, providerDown, 1, types.AIStatusTimedOut},
		// The OpenRouter client marks 401, 402 and 403 service unavailable, and every other 4xx but 408 and 429 an invalid operation.
		{"exhausted credits (402) fail at once", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 2}, 0, ierr.NewError("openrouter api request failed").Mark(ierr.ErrServiceUnavailable), 1, types.AIStatusFailed},
		{"a rejected request (400) fails at once", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 2}, 0, ierr.NewError("openrouter api request failed").Mark(ierr.ErrInvalidOperation), 1, types.AIStatusFailed},
		{"an unprocessable request (422) fails at once", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 2}, 0, ierr.NewError("openrouter api request failed").Mark(ierr.ErrInvalidOperation), 1, types.AIStatusFailed},
		{"a rate limit (429) is retried", config.CustomerMatchConfig{Enabled: true, PaymentAIRetries: 1}, 0, ierr.NewError("openrouter api request failed").Mark(ierr.ErrTooManyRequests), 2, types.AIStatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failing := &failingMatcher{err: tt.err}
			m := newPayerMatcher(failing, &config.Configuration{CustomerMatch: tt.cfg})
			callCtx := ctx
			if tt.timeout > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, tt.timeout)
				defer cancel()
			}
			_, status := m.Assist(callCtx, fixedDirectory{}, req)
			require.Equal(t, tt.want, status)
			require.Equal(t, tt.wantCalls, failing.calls)
		})
	}
}

// A cached answer drops a customer the directory no longer has; a full cache drops expired answers first.
func TestPayerMatcherCache(t *testing.T) {
	ctx := context.Background()
	m := newPayerMatcher(nil, nil)
	extraction := &types.AIPaymentExtraction{PayerName: "ACME"}
	m.store("k", &types.AIMatchEvidence{CustomerID: "cust_gone", Extracted: extraction})

	cached, ok := m.cached("k")
	require.True(t, ok)
	kept := m.stillInDirectory(ctx, fixedDirectory{ids: map[string]bool{}}, cached)
	require.Equal(t, &types.AIMatchEvidence{Extracted: extraction}, kept, "the narration's reading stays, the customer goes")
	require.Equal(t, "cust_gone", cached.CustomerID, "the shared cached answer is not changed")
	require.Nil(t, m.stillInDirectory(ctx, fixedDirectory{}, &types.AIMatchEvidence{CustomerID: "cust_gone"}))
	require.Same(t, cached, m.stillInDirectory(ctx, fixedDirectory{ids: map[string]bool{"cust_gone": true}}, cached))

	for i := 0; i < payerMatchCacheMax; i++ {
		m.cache[fmt.Sprint("old", i)] = payerMatchEntry{until: time.Now().Add(-time.Minute)}
	}
	m.store("fresh", nil)
	require.ElementsMatch(t, []string{"k", "fresh"}, lo.Keys(m.cache), "expired answers are swept once the cache is full")
}

// recordingMatcher remembers every payer the AI was asked about.
type recordingMatcher struct {
	mu    sync.Mutex
	asked []string
}

func (f *recordingMatcher) IsConfigured() bool { return true }

func (f *recordingMatcher) Match(_ context.Context, req *customermatch.MatchRequest, _ customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req.LegalName+" | "+req.Narration)
	return &customermatch.MatchResult{Candidates: []customermatch.Candidate{}}, nil
}

// Payments that named their invoice when created (Record payment, payment link, gateway, API) are matched by the
// system: no classification, AI call, suggestion or person's action ever reaches them.
func (s *PaymentMatchingSuite) TestPaymentRowsAreMatchedBySystemAndNeverMatched() {
	ctx := s.GetContext()
	at := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	for id, method := range map[string]types.PaymentMethodType{"pay_recorded": types.PaymentMethodTypeOffline, "pay_link": types.PaymentMethodTypePaymentLink} {
		s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
			ID: id, IdempotencyKey: "key_" + id, PaymentMethodType: method,
			DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_MOCK-ND-45",
			Amount: decimal.NewFromInt(100), Currency: "usd", PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: &at,
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	before := lo.SliceToMap(s.payments(ctx), func(p *payment.Payment) (string, payment.Payment) { return p.ID, *p })

	fake := &recordingMatcher{}
	cfg := *s.GetConfig()
	cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true}
	params := s.serviceParams
	params.Config = &cfg
	matching := NewPaymentMatchingService(params, fake)
	imports := NewPaymentImportService(params, matching)

	csv := "Date,Narration,Payer,Credit,Currency\n2026-11-25,NEFT CR MOCK-ND-45,EMBER FOODS,9065.00,USD\n"
	done, err := imports.Commit(ctx, upload("sys.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Sys Bank"}))
	s.Require().NoError(err)
	line := done.Rows[0].BankTransactionID

	// Every way into matching: a classify of everything with the AI, one naming the payments, and the invoice-change
	// rematch for the payments' customer.
	err = matching.(*paymentMatchingService).classify(ctx, classifyScope{useAI: true})
	s.Require().NoError(err)
	err = matching.(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{"pay_recorded", "pay_link"}, autoApply: true})
	s.Require().NoError(err, "a payment id names no bank line")
	s.Require().NoError(matching.RematchCustomers(ctx, []string{"cust_ember"}))

	s.NotEmpty(fake.asked)
	for _, q := range fake.asked {
		s.Equal("EMBER FOODS | NEFT CR MOCK-ND-45", q, "the AI is only ever asked about the bank line")
	}
	for id, was := range before {
		now, err := s.GetStores().PaymentRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(was.UpdatedAt, now.UpdatedAt, "%s is never written by matching", id)
		s.Equal(was.Metadata, now.Metadata, id)
	}

	for name, call := range map[string]func(string) error{
		"confirm": func(id string) error {
			_, err := matching.Confirm(ctx, id, dto.ConfirmBankTransactionRequest{})
			return err
		},
		"edit": func(id string) error {
			_, err := matching.UpdateBankTransaction(ctx, id, dto.UpdateBankTransactionRequest{})
			return err
		},
		"ignore": func(id string) error {
			_, err := matching.Ignore(ctx, id, dto.BankTransactionReasonRequest{Reason: "x"})
			return err
		},
		"duplicate": func(id string) error {
			_, err := matching.MarkDuplicate(ctx, id, dto.MarkDuplicateRequest{DuplicateOfID: line})
			return err
		},
		"undo": func(id string) error {
			_, err := matching.Reopen(ctx, id, dto.BankTransactionReasonRequest{Reason: "x"})
			return err
		},
	} {
		s.True(ierr.IsNotFound(call("pay_recorded")), "%s on a payment row is a 404", name)
	}

	_, err = matching.Confirm(ctx, line, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember"), Split: split(0, pays("inv_MOCK-ND-45", 8965), pays("inv_MOCK-ND-22", 100))})
	s.True(ierr.IsValidation(err), "an invoice of another customer: %v", err)
	_, err = matching.Confirm(ctx, line, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember"), Split: split(100, pays("inv_MOCK-ND-45", 8965))})
	s.Require().NoError(err)

	list, err := matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	confirmedBy := lo.SliceToMap(list.Items, func(t *dto.TransactionResponse) (string, string) {
		return t.BankTransaction.ID, lo.FromPtr(t.BankTransaction.ConfirmedBy)
	})
	s.NotContains(confirmedBy, "pay_recorded", "a payment is not a transactions row")
	s.NotContains(confirmedBy, "pay_link")
	s.NotEqual(types.ActorIDBankAutoApply, confirmedBy[line], "a confirmed bank line was matched by a person")
	s.NotEmpty(confirmedBy[line])
}

// A currency column gives each row its own currency; preview totals are per currency, never summed across them.
func (s *PaymentMatchingSuite) TestImportOfAMultiCurrencyStatement() {
	ctx := s.GetContext()
	csv := "Date,Narration,Txn ID,Credit,Debit,Currency\n" +
		"2026-11-20,WIRE IN HOOLI INC,MC-1,2000.00,,USD\n" +
		"2026-11-21,NEFT CR JUNIPER ENERGY,MC-2,150000.00,,INR\n" +
		"2026-11-22,WIRE IN ACME GMBH,MC-3,500.50,,eur\n" +
		"2026-11-23,WIRE IN HOOLI INC,MC-4,1000.00,,USD\n" +
		"2026-11-24,BANK FEES,MC-5,,25.00,USD\n" +
		"2026-11-25,NEFT CR NO CURRENCY,MC-6,700.00,,\n"
	req := dto.PaymentImportRequest{BankAccountLabel: "Multi Bank", Currency: "GBP"}

	preview, err := s.imports.Preview(ctx, upload("multi.csv", []byte(csv), req))
	s.Require().NoError(err)
	s.Equal([]string{"usd", "inr", "eur", "usd", "usd", "gbp"}, lo.Map(preview.Rows, func(r types.StatementRow, _ int) string { return r.Currency }),
		"each row's own currency; the request currency only fills a blank cell")
	s.Equal(map[string]int{"NEW": 5, "DEBIT_IGNORED": 1}, preview.Summary)
	s.Equal([]dto.PaymentImportCurrencyTotal{
		{Currency: "eur", CreditCount: 1, CreditAmount: decimal.RequireFromString("500.5"), NewCount: 1, NewAmount: decimal.RequireFromString("500.5")},
		{Currency: "gbp", CreditCount: 1, CreditAmount: decimal.RequireFromString("700"), NewCount: 1, NewAmount: decimal.RequireFromString("700")},
		{Currency: "inr", CreditCount: 1, CreditAmount: decimal.RequireFromString("150000"), NewCount: 1, NewAmount: decimal.RequireFromString("150000")},
		{Currency: "usd", CreditCount: 2, CreditAmount: decimal.RequireFromString("3000"), NewCount: 2, NewAmount: decimal.RequireFromString("3000")},
	}, preview.CurrencyTotals)

	committed, err := s.imports.Commit(ctx, upload("multi.csv", []byte(csv), req))
	s.Require().NoError(err)
	s.Equal(5, committed.Summary["created"])
	s.Equal("inr", s.line(ctx, committed.Rows[1].BankTransactionID).Currency)

	again, err := s.imports.Preview(ctx, upload("multi.csv", []byte(csv), req))
	s.Require().NoError(err)
	usd, ok := lo.Find(again.CurrencyTotals, func(t dto.PaymentImportCurrencyTotal) bool { return t.Currency == "usd" })
	s.Require().True(ok)
	s.Equal(2, usd.CreditCount, "already imported credits still count as the statement's credits")
	s.Equal(0, usd.NewCount)
	s.True(usd.NewAmount.IsZero())
}

// Typed credits go through the same dedupe, write and classify path as the file's rows.
func (s *PaymentMatchingSuite) TestImportOfEnteredLines() {
	ctx := s.GetContext()
	csv := "Date,Narration,Txn ID,Credit,Currency\n" +
		"2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,EN-1,9065.00,USD\n" +
		"20th Nov,ACH CREDIT COBALT ANALYTICS,EN-2,6551.00,USD\n"
	entered := []dto.EnteredStatementLine{
		{SourceRowIndex: lo.ToPtr(2), Date: "2026-11-20", Amount: decimal.RequireFromString("6551"), Narration: "ACH CREDIT COBALT ANALYTICS"},
		{Date: "2026-11-22", Amount: decimal.RequireFromString("1200.456"), Currency: "INR", Payer: "Juniper Energy", Reference: "UTR-77"},
	}
	req := dto.PaymentImportRequest{BankAccountLabel: "Typed Bank", EnteredLines: entered}

	s.Run("preview shows the typed lines as NEW rows", func() {
		preview, err := s.imports.Preview(ctx, upload("typed.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Equal(map[string]int{"NEW": 3}, preview.Summary)
		s.Require().Len(preview.Rows, 3)

		replaced := preview.Rows[1]
		s.Equal(2, replaced.Index, "keeps the unreadable row's index")
		s.Equal("EN-2", replaced.TransactionID, "and the bank's id for it")
		s.True(replaced.Entered)
		s.Equal("usd", replaced.Currency, "defaults to the statement's currency")
		s.Equal("COBALT ANALYTICS", replaced.Payer)
		s.True(replaced.PayerGuessed)

		added := preview.Rows[2]
		s.Equal(3, added.Index)
		s.True(added.Entered)
		s.Equal("inr", added.Currency)
		s.Equal("1200.46", added.Amount, "rounded to the currency")
		s.Equal("Juniper Energy", added.Payer)
		s.NotEmpty(added.ExternalID)
	})

	s.Run("commit writes them as PENDING lines", func() {
		committed, err := s.imports.Commit(ctx, upload("typed.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Equal(3, committed.Summary["created"])
		line := s.line(ctx, committed.Rows[2].BankTransactionID)
		s.Equal("inr", line.Currency)
		s.Equal("UTR-77", lo.FromPtr(line.Narration))
		s.Equal("Juniper Energy", lo.FromPtr(line.PayerName))
		s.Equal(types.BankTransactionStatusPending, line.ReconciliationStatus)

		for _, row := range committed.Rows {
			s.Equal(types.BankTransactionSourceStatementUpload, s.line(ctx, row.BankTransactionID).Source, "file rows and typed lines alike")
		}
		detail, err := s.matching.GetBankTransaction(ctx, committed.Rows[2].BankTransactionID)
		s.Require().NoError(err)
		s.Equal(types.BankTransactionSourceStatementUpload, detail.Source)
		list, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
		s.Require().NoError(err)
		s.Require().NotEmpty(list.Items)
		for _, item := range list.Items {
			s.Equal(types.BankTransactionSourceStatementUpload, item.BankTransaction.Source)
		}
	})

	s.Run("the same typed lines again are already imported", func() {
		again, err := s.imports.Preview(ctx, upload("typed.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Equal(map[string]int{"ALREADY_IMPORTED": 3}, again.Summary)
	})

	s.Run("a line that cannot be a credit is refused", func() {
		tests := []struct {
			name string
			line dto.EnteredStatementLine
		}{
			{"zero amount", dto.EnteredStatementLine{Date: "2026-11-22", Amount: decimal.Zero}},
			{"negative amount", dto.EnteredStatementLine{Date: "2026-11-22", Amount: decimal.RequireFromString("-5")}},
			{"an amount that rounds to zero in its currency", dto.EnteredStatementLine{Date: "2026-11-22", Amount: decimal.RequireFromString("0.001")}},
			{"bad date", dto.EnteredStatementLine{Date: "22/11/2026", Amount: decimal.RequireFromString("5")}},
			{"unknown currency", dto.EnteredStatementLine{Date: "2026-11-22", Amount: decimal.RequireFromString("5"), Currency: "ZZZ"}},
			{"replaces a readable row", dto.EnteredStatementLine{SourceRowIndex: lo.ToPtr(1), Date: "2026-11-22", Amount: decimal.RequireFromString("5")}},
			{"replaces a row past the end", dto.EnteredStatementLine{SourceRowIndex: lo.ToPtr(9), Date: "2026-11-22", Amount: decimal.RequireFromString("5")}},
		}
		for _, tt := range tests {
			_, err := s.imports.Preview(ctx, upload("typed.csv", []byte(csv), dto.PaymentImportRequest{
				BankAccountLabel: "Typed Bank", EnteredLines: []dto.EnteredStatementLine{tt.line}}))
			s.Require().Error(err, tt.name)
			s.True(ierr.IsValidation(err), tt.name)
		}

		twice := dto.EnteredStatementLine{SourceRowIndex: lo.ToPtr(2), Date: "2026-11-22", Amount: decimal.RequireFromString("5")}
		_, err := s.imports.Preview(ctx, upload("typed.csv", []byte(csv), dto.PaymentImportRequest{
			BankAccountLabel: "Typed Bank", EnteredLines: []dto.EnteredStatementLine{twice, twice}}))
		s.True(ierr.IsValidation(err), "one unreadable row is replaced once")
	})
}

// A date order that leaves credits unreadable which the other order reads is reported, and commit refuses it until
// the person changes the order or confirms; a file that proves its order only suggests it.
func (s *PaymentMatchingSuite) TestImportDateOrderWarning() {
	ctx := s.GetContext()
	// Day-first dates: 20/11 and 25/11 prove it; 07/11 reads both ways; the debit never counts.
	csv := "Date,Narration,Txn ID,Credit,Debit,Currency\n" +
		"07/11/2026,NEFT CR EMBER FOODS,DO-1,100.00,,USD\n" +
		"20/11/2026,NEFT CR COBALT ANALYTICS,DO-2,200.00,,USD\n" +
		"25/11/2026,NEFT CR JUNIPER ENERGY,DO-3,300.00,,INR\n" +
		"26/11/2026,BANK FEES,DO-4,,5.00,USD\n"
	base := dto.PaymentImportRequest{BankAccountLabel: "Order Bank"}
	withOrder := func(order types.StatementDateOrder) dto.PaymentImportRequest {
		req := base
		req.DateOrder = order
		return req
	}

	tests := []struct {
		name          string
		req           dto.PaymentImportRequest
		wantWarning   *types.DateOrderWarning
		wantSuggested *types.StatementDateOrder
		wantUnread    int
	}{
		{name: "detected order reads every credit", req: base},
		{name: "the proven order reads every credit", req: withOrder(types.StatementDateOrderDayFirst)},
		{
			name: "the wrong order is warned about and the proven one suggested",
			req:  withOrder(types.StatementDateOrderMonthFirst),
			wantWarning: &types.DateOrderWarning{ReadableWith: types.StatementDateOrderDayFirst, UnreadableCredits: 2, ByCurrency: []types.DateOrderWarningCurrency{
				{Currency: "inr", Count: 1, Amount: decimal.RequireFromString("300")},
				{Currency: "usd", Count: 1, Amount: decimal.RequireFromString("200")},
			}},
			wantSuggested: lo.ToPtr(types.StatementDateOrderDayFirst),
			wantUnread:    2,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			preview, err := s.imports.Preview(ctx, upload("order.csv", []byte(csv), tt.req))
			s.Require().NoError(err)
			s.Equal(tt.wantWarning, preview.DateOrderWarning)
			s.Equal(tt.wantSuggested, preview.SuggestedDateOrder)
			s.Equal(tt.wantUnread, preview.UnreadableCredits, "unreadable credits, apart from the unreadable debit")
		})
	}

	s.Run("commit refuses the warned order until confirmed", func() {
		_, err := s.imports.Commit(ctx, upload("order.csv", []byte(csv), withOrder(types.StatementDateOrderMonthFirst)))
		s.Require().Error(err)
		s.True(ierr.IsValidation(err))

		confirmed := withOrder(types.StatementDateOrderMonthFirst)
		confirmed.ConfirmDateOrder = true
		committed, err := s.imports.Commit(ctx, upload("order.csv", []byte(csv), confirmed))
		s.Require().NoError(err)
		s.Equal(1, committed.Summary["created"], "only the credit both orders read")
	})

	s.Run("a typed line for an unreadable credit clears the warning", func() {
		req := withOrder(types.StatementDateOrderMonthFirst)
		req.EnteredLines = []dto.EnteredStatementLine{
			{SourceRowIndex: lo.ToPtr(2), Date: "2026-11-20", Amount: decimal.RequireFromString("200"), Narration: "NEFT CR COBALT ANALYTICS"},
			{SourceRowIndex: lo.ToPtr(3), Date: "2026-11-25", Amount: decimal.RequireFromString("300"), Currency: "INR", Narration: "NEFT CR JUNIPER ENERGY"},
		}
		preview, err := s.imports.Preview(ctx, upload("order.csv", []byte(csv), req))
		s.Require().NoError(err)
		s.Nil(preview.DateOrderWarning)
		s.Equal(0, preview.UnreadableCredits)
	})
}

// A payer name is learned only when it is specific: three letters at least, counted as letters, not bytes.
func TestIsSpecificName(t *testing.T) {
	s := &paymentMatchingService{}
	for name, want := range map[string]bool{"abc": true, "ÅÖ": false, "åöä": true, "neft cr": false, "willow media": true} {
		require.Equal(t, want, s.isSpecificName(name), name)
	}
}
