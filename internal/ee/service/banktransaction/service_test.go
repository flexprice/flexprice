package banktransaction

import (
	"context"
	"strings"
	"testing"
	"time"

	cockroacherrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type BankTransactionServiceSuite struct {
	testutil.BaseServiceTestSuite
	svc    BankTransactionService
	params service.ServiceParams
}

func TestBankTransactionServiceSuite(t *testing.T) {
	suite.Run(t, new(BankTransactionServiceSuite))
}

func (s *BankTransactionServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	st := s.GetStores()
	params := service.ServiceParams{
		Logger: s.GetLogger(), Config: s.GetConfig(), DB: s.GetDB(),
		CustomerRepo: st.CustomerRepo, InvoiceRepo: st.InvoiceRepo, PaymentRepo: st.PaymentRepo,
		BankTransactionRepo: st.BankTransactionRepo, AliasRepo: st.AliasRepo, SubRepo: st.SubscriptionRepo,
		PlanRepo: st.PlanRepo, PriceRepo: st.PriceRepo, EventRepo: st.EventRepo, MeterRepo: st.MeterRepo,
		EntitlementRepo: st.EntitlementRepo, EnvironmentRepo: st.EnvironmentRepo, SettingsRepo: st.SettingsRepo,
		FeatureRepo: st.FeatureRepo, TenantRepo: st.TenantRepo, UserRepo: st.UserRepo, AuthRepo: st.AuthRepo,
		WalletRepo: st.WalletRepo, ConnectionRepo: st.ConnectionRepo, CheckoutSessionRepo: st.CheckoutSessionRepo,
		EntityIntegrationMappingRepo: st.EntityIntegrationMappingRepo,
		EventPublisher:               s.GetPublisher(), WebhookPublisher: s.GetWebhookPublisher(),
	}
	s.params = params
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), st.AliasRepo, s.GetConfig(), s.GetLogger())
	s.svc = NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())
}

func (s *BankTransactionServiceSuite) upload(name string, data []byte) *bankline.StatementImportRequest {
	return &bankline.StatementImportRequest{FileName: name, Data: data}
}

// Importing writes each credit once: a file read again, or another file repeating its rows, adds only what is new.
func (s *BankTransactionServiceSuite) TestImportStatement() {
	ctx := s.GetContext()
	nov1 := readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")
	nov2 := readStatementFixture(s.T(), "acme-sandbox-statement-nov-2-overlap.csv")

	preview, err := s.svc.PreviewImport(ctx, s.upload("nov-1.csv", nov1))
	s.Require().NoError(err)
	s.Empty(preview.LineIDs)
	lines, err := s.GetStores().BankTransactionRepo.Count(ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Zero(lines, "a preview writes nothing")

	first, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", nov1))
	s.Require().NoError(err)
	s.Equal(preview.Counts, first.Counts)
	s.Len(first.LineIDs, first.Counts[types.StatementRowStatusNew])
	s.NotZero(first.Counts[types.StatementRowStatusNew])
	line, err := s.GetStores().BankTransactionRepo.Get(ctx, first.LineIDs[0])
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, line.ReconciliationStatus)
	s.Equal(types.BankTransactionSourceStatementUpload, line.Source)
	s.Equal(first.FileSHA256, line.FileSHA256)
	s.Equal("nov-1.csv", line.FileName)

	again, err := s.svc.ImportStatement(ctx, s.upload("nov-1-again.csv", nov1))
	s.Require().NoError(err)
	s.Empty(again.LineIDs)
	// An already imported row names the line it was imported as.
	byKey := lo.SliceToMap(first.Rows, func(r bankline.StatementRow) (string, int) { return r.IdempotencyKey, r.Index })
	for _, r := range again.Rows {
		if r.Status != types.StatementRowStatusAlreadyImported {
			s.Empty(r.ExistingBankTransactionID)
			continue
		}
		existing, err := s.GetStores().BankTransactionRepo.Get(ctx, r.ExistingBankTransactionID)
		s.Require().NoError(err)
		s.Equal(r.IdempotencyKey, existing.IdempotencyKey)
		s.Contains(byKey, r.IdempotencyKey)
	}
	s.Equal(first.Counts[types.StatementRowStatusNew], again.Counts[types.StatementRowStatusAlreadyImported])

	overlap, err := s.svc.ImportStatement(ctx, s.upload("nov-2.csv", nov2))
	s.Require().NoError(err)
	s.Equal(4, overlap.Counts[types.StatementRowStatusAlreadyImported], "nov-2 repeats four rows of nov-1")
	s.Len(overlap.LineIDs, overlap.Counts[types.StatementRowStatusNew])

	total, err := s.GetStores().BankTransactionRepo.Count(ctx, &types.BankTransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Equal(len(first.LineIDs)+len(overlap.LineIDs), total)
}

// A line is known by its account's full number and, when the bank gives one, its transaction id.
func (s *BankTransactionServiceSuite) TestImportStatement_LineIdentity() {
	ctx := s.GetContext()
	statement := func(account, rows string) []byte {
		return []byte("Account Number: " + account + "\nCurrency: USD\nDate,Description,Transaction ID,Credit,Balance\n" + rows)
	}
	statuses := func(imp *bankline.StatementImport) []types.StatementRowStatus {
		return lo.Map(imp.Rows, func(r bankline.StatementRow, _ int) types.StatementRowStatus { return r.Status })
	}
	tests := []struct {
		name         string
		first, again []byte
		want         []types.StatementRowStatus
	}{
		{"another account with the same last four digits is new",
			statement("1234567890", "2026-11-20,WIRE IN HOOLI,,100.00,100.00\n"),
			statement("2234567890", "2026-11-20,WIRE IN HOOLI,,100.00,100.00\n"),
			[]types.StatementRowStatus{types.StatementRowStatusNew}},
		{"a re-sent row with a corrected narration and balance is already imported",
			statement("3234567890", "2026-11-20,WIRE IN HOOLI,TX-1,100.00,100.00\n"),
			statement("3234567890", "2026-11-20,WIRE IN HOOLI INC CORRECTED,TX-1,100.00,250.00\n"),
			[]types.StatementRowStatus{types.StatementRowStatusAlreadyImported}},
		{"two rows with one transaction id in a file stay two lines",
			statement("4234567890", "2026-11-20,WIRE IN HOOLI,TX-2,100.00,100.00\n"),
			statement("4234567890", "2026-11-20,WIRE IN HOOLI,TX-2,100.00,100.00\n2026-11-21,WIRE IN HOOLI,TX-2,50.00,150.00\n"),
			[]types.StatementRowStatus{types.StatementRowStatusAlreadyImported, types.StatementRowStatusNew}},
		{"two identical rows with one transaction id stay two lines",
			statement("5234567890", "2026-11-20,WIRE IN HOOLI,TX-3,100.00,100.00\n"),
			statement("5234567890", "2026-11-20,WIRE IN HOOLI,TX-3,100.00,100.00\n2026-11-20,WIRE IN HOOLI,TX-3,100.00,200.00\n"),
			[]types.StatementRowStatus{types.StatementRowStatusAlreadyImported, types.StatementRowStatusNew}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			first, err := s.svc.ImportStatement(ctx, s.upload(tt.name+"-1.csv", tt.first))
			s.Require().NoError(err)
			s.Equal([]types.StatementRowStatus{types.StatementRowStatusNew}, statuses(first))
			again, err := s.svc.ImportStatement(ctx, s.upload(tt.name+"-2.csv", tt.again))
			s.Require().NoError(err)
			s.Equal(tt.want, statuses(again))
		})
	}
}

// A row sharing its transaction id with another row of an imported file is the line with its own date and amount.
func (s *BankTransactionServiceSuite) TestImportStatement_SharedTransactionIDNamesItsOwnLine() {
	ctx := s.GetContext()
	statement := func(rows string) []byte {
		return []byte("Account Number: 6234567890\nCurrency: USD\nDate,Description,Transaction ID,Credit,Balance\n" + rows)
	}
	first, err := s.svc.ImportStatement(ctx, s.upload("a.csv", statement("2026-11-20,WIRE IN HOOLI,TX-2,100.00,100.00\n2026-11-21,WIRE IN HOOLI,TX-2,50.00,150.00\n")))
	s.Require().NoError(err)
	s.Require().Len(first.LineIDs, 2)

	again, err := s.svc.PreviewImport(ctx, s.upload("b.csv", statement("2026-11-21,WIRE IN HOOLI,TX-2,50.00,150.00\n")))
	s.Require().NoError(err)
	s.Require().Len(again.Rows, 1)
	s.Equal(types.StatementRowStatusAlreadyImported, again.Rows[0].Status)
	existing, err := s.GetStores().BankTransactionRepo.Get(ctx, again.Rows[0].ExistingBankTransactionID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(50).Equal(existing.Amount), "names the $50 line, not the $100 one: %s", existing.Amount)
}

func (s *BankTransactionServiceSuite) TestImportStatement_Refuses() {
	ctx := s.GetContext()
	nov1 := readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")
	for name, req := range map[string]*bankline.StatementImportRequest{
		"empty file":         {FileName: "a.csv"},
		"no file name":       {Data: nov1},
		"unknown date order": {FileName: "a.csv", Data: nov1, DateOrder: "year_first"},
		"unknown currency":   {FileName: "a.csv", Data: nov1, Currency: "zzz"},
		"unknown column":     {FileName: "a.csv", Data: nov1, Mapping: types.StatementMapping{types.StatementColumnDate: "When"}},
	} {
		_, err := s.svc.ImportStatement(ctx, req)
		s.True(ierr.IsValidation(err), "%s: %v", name, err)
	}
}

// A request's date order and currency replace what was detected.
func (s *BankTransactionServiceSuite) TestPreviewImport_RequestChoices() {
	ctx := s.GetContext()
	csv := []byte("Date,Description,Credit\n04/05/2026,ACH CREDIT NIMBUS LOGISTICS,100.00\n")
	got, err := s.svc.PreviewImport(ctx, &bankline.StatementImportRequest{
		FileName: "a.csv", Data: csv, DateOrder: types.StatementDateOrderMonthFirst, Currency: "EUR",
	})
	s.Require().NoError(err)
	s.Equal([]string{"Date", "Description", "Credit"}, got.Headers)
	s.Equal(types.StatementDateOrderMonthFirst, got.DateOrder)
	s.Empty(got.DetectedCurrency)
	s.Require().Len(got.Rows, 1)
	s.Equal("eur", got.Rows[0].Currency)
	s.Equal(4, int(got.Rows[0].ValueDate.Month()))

	// The title block's currency wins over the request's; a row's own symbol wins over both.
	titled := []byte("Currency: INR\nDate,Description,Credit\n04/05/2026,ACH CREDIT NIMBUS,100.00\n05/05/2026,WIRE HOOLI,$20.00\n")
	got, err = s.svc.PreviewImport(ctx, &bankline.StatementImportRequest{FileName: "b.csv", Data: titled, Currency: "EUR"})
	s.Require().NoError(err)
	s.Equal("inr", got.DetectedCurrency)
	s.Equal([]string{"inr", "usd"}, lo.Map(got.Rows, func(r bankline.StatementRow, _ int) string { return r.Currency }))
}

// A file whose columns cannot be mapped is refused with its header row, so the console can offer the mapping.
func (s *BankTransactionServiceSuite) TestPreviewImport_MissingColumnsNamesHeaders() {
	_, err := s.svc.PreviewImport(s.GetContext(), &bankline.StatementImportRequest{FileName: "a.csv", Data: []byte("Posted,Memo,In\n04/05/2026,WIRE HOOLI,100.00\n")})
	s.Require().True(ierr.IsValidation(err), "%v", err)
	var payloads []string
	for _, d := range cockroacherrors.GetAllSafeDetails(err) {
		payloads = append(payloads, d.SafeDetails...)
	}
	s.Contains(strings.Join(payloads, " "), `"headers":["Posted","Memo","In"]`)
}

// A sent mapping is merged with detection: the person's columns win, detection fills the rest, and an empty value
// leaves the detected column bound.
func (s *BankTransactionServiceSuite) TestPreviewImport_PartialMappingFillsFromDetection() {
	ctx := s.GetContext()
	preview := func(csv string, mapping types.StatementMapping) (*bankline.StatementImport, error) {
		return s.svc.PreviewImport(ctx, &bankline.StatementImportRequest{FileName: "a.csv", Data: []byte(csv), Currency: "USD", Mapping: mapping})
	}
	csv := "Txn Posted On,Description,Cr Amount\n20/11/2026,WIRE IN HOOLI,100.00\n"

	_, err := preview(csv, nil)
	s.Require().True(ierr.IsValidation(err), "%v", err)
	var payloads []string
	for _, d := range cockroacherrors.GetAllSafeDetails(err) {
		payloads = append(payloads, d.SafeDetails...)
	}
	s.Contains(strings.Join(payloads, " "), `"missing_columns":["date"]`)
	s.Contains(strings.Join(payloads, " "), `"headers":["Txn Posted On","Description","Cr Amount"]`)

	got, err := preview(csv, types.StatementMapping{types.StatementColumnDate: "Txn Posted On"})
	s.Require().NoError(err)
	s.Equal("Txn Posted On", got.Mapping[types.StatementColumnDate])
	s.Equal("Description", got.Mapping[types.StatementColumnNarration])
	s.Equal("Cr Amount", got.Mapping[types.StatementColumnCredit])
	s.Require().Len(got.Rows, 1)
	s.Equal(types.StatementRowStatusNew, got.Rows[0].Status)
	s.Equal(20, got.Rows[0].ValueDate.Day())
	s.Equal("WIRE IN HOOLI", got.Rows[0].Narration)

	// A sent column wins over the detected one; an empty value leaves the detected column bound.
	withRemarks := "Txn Posted On,Description,Cr Amount,Remarks\n20/11/2026,WIRE IN HOOLI,100.00,REF 1\n"
	got, err = preview(withRemarks, types.StatementMapping{
		types.StatementColumnDate: "Txn Posted On", types.StatementColumnNarration: "Remarks", types.StatementColumnCredit: "",
	})
	s.Require().NoError(err)
	s.Equal("Remarks", got.Mapping[types.StatementColumnNarration])
	s.Equal("Cr Amount", got.Mapping[types.StatementColumnCredit])
	s.Equal("REF 1", got.Rows[0].Narration)
}

func (s *BankTransactionServiceSuite) seed(amount int64) (*bankline.BankTransaction, []*invoice.Invoice) {
	ctx := s.GetContext()
	base := types.GetDefaultBaseModel(ctx)
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: "cust_acme", Name: "Acme", ExternalID: "acme", BaseModel: base}))
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: "cust_other", Name: "Other", ExternalID: "other", BaseModel: base}))
	var invoices []*invoice.Invoice
	for _, inv := range []struct {
		id, customerID, currency string
		status                   types.InvoiceStatus
	}{
		{"inv_a", "cust_acme", "usd", types.InvoiceStatusFinalized},
		{"inv_b", "cust_acme", "usd", types.InvoiceStatusFinalized},
		{"inv_eur", "cust_acme", "eur", types.InvoiceStatusFinalized},
		{"inv_draft", "cust_acme", "usd", types.InvoiceStatusDraft},
		{"inv_other", "cust_other", "usd", types.InvoiceStatusFinalized},
	} {
		i := &invoice.Invoice{ID: inv.id, CustomerID: inv.customerID, Currency: inv.currency, InvoiceType: types.InvoiceTypeOneOff,
			InvoiceNumber: lo.ToPtr(strings.ToUpper(strings.ReplaceAll(inv.id, "_", "-"))),
			InvoiceStatus: inv.status, PaymentStatus: types.PaymentStatusPending, AmountDue: decimal.NewFromInt(100),
			AmountRemaining: decimal.NewFromInt(100), BaseModel: base}
		s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, i))
		invoices = append(invoices, i)
	}
	line := &bankline.BankTransaction{ID: "btxn_1", IdempotencyKey: "key_1", FileSHA256: "sha", FileName: "a.csv",
		Amount: decimal.NewFromInt(amount), Currency: "usd", PayerName: "ACME CORP LTD",
		Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{line}))
	return line, invoices
}

// Confirming pays each invoice through a succeeded, processed payment that names the line, keeps the rest on the
// line, and learns the payer.
func (s *BankTransactionServiceSuite) TestConfirm() {
	ctx := s.GetContext()
	line, _ := s.seed(250)
	split := []types.BankTransactionSplitLine{
		{InvoiceID: "inv_b", Amount: decimal.NewFromInt(100)},
		{InvoiceID: "inv_a", Amount: decimal.NewFromInt(60)},
	}

	got, err := s.svc.Confirm(ctx, line.ID, "cust_acme", split)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusConfirmed, got.ReconciliationStatus)
	s.Equal("cust_acme", lo.FromPtr(got.CustomerID))
	s.True(decimal.NewFromInt(90).Equal(got.Split.UnappliedAmount), got.Split.UnappliedAmount.String())
	s.Equal("Acme", got.Split.CustomerName)
	s.Equal([]string{"INV-B", "INV-A"}, lo.Map(got.Split.Lines, func(l types.BankTransactionSplitLine, _ int) string { return l.InvoiceNumber }))
	s.Empty(split[0].InvoiceNumber, "the request's lines are left as sent")
	stored, err := s.GetStores().BankTransactionRepo.Get(ctx, line.ID)
	s.Require().NoError(err)
	s.Equal(got.Split, stored.Split)
	s.NotNil(got.ConfirmedAt)

	payments, err := s.GetStores().PaymentRepo.List(ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), BankTransactionID: lo.ToPtr(line.ID)})
	s.Require().NoError(err)
	s.Len(payments, 2)
	for _, p := range payments {
		s.Equal(types.PaymentStatusSucceeded, p.PaymentStatus)
		s.Equal(types.PaymentMethodTypeOffline, p.PaymentMethodType)
	}
	a, err := s.GetStores().InvoiceRepo.Get(ctx, "inv_a")
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(40).Equal(a.AmountRemaining), a.AmountRemaining.String())

	learned, err := s.GetStores().AliasRepo.Find(ctx, types.AliasEntityTypeCustomer,
		[]string{customersuggestion.AliasKey("ACME CORP LTD", types.SuggestionSubjectBankPayment)})
	s.Require().NoError(err)
	s.Equal([]string{"cust_acme"}, lo.Values(learned))

	// The same choice again returns the line; another choice is refused.
	again, err := s.svc.Confirm(ctx, line.ID, "cust_acme", []types.BankTransactionSplitLine{split[1], split[0]})
	s.Require().NoError(err)
	s.Equal(got.ConfirmedAt, again.ConfirmedAt)
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", split[:1])
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []types.BankTransactionSplitLine{split[1], split[1]})
	s.True(ierr.IsVersionConflict(err), "naming a stored invoice twice is another choice: %v", err)
	payments, err = s.GetStores().PaymentRepo.List(ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), BankTransactionID: lo.ToPtr(line.ID)})
	s.Require().NoError(err)
	s.Len(payments, 2, "a repeated confirm pays nothing more")
}

func (s *BankTransactionServiceSuite) TestConfirm_Refuses() {
	ctx := s.GetContext()
	line, _ := s.seed(150)
	pay := func(invoiceID string, amount int64) []types.BankTransactionSplitLine {
		return []types.BankTransactionSplitLine{{InvoiceID: invoiceID, Amount: decimal.NewFromInt(amount)}}
	}
	tests := []struct {
		name     string
		customer string
		split    []types.BankTransactionSplitLine
	}{
		{"no invoice", "cust_acme", nil},
		{"no customer", "", pay("inv_a", 10)},
		{"more than the line", "cust_acme", append(pay("inv_a", 100), pay("inv_b", 100)...)},
		{"more than the invoice owes", "cust_acme", pay("inv_a", 120)},
		{"another customer's invoice", "cust_acme", pay("inv_other", 10)},
		{"another currency", "cust_acme", pay("inv_eur", 10)},
		{"a draft invoice", "cust_acme", pay("inv_draft", 10)},
		{"an invoice twice", "cust_acme", append(pay("inv_a", 10), pay("inv_a", 10)...)},
		// The first invoice is fine; the confirm is refused before it is paid.
		{"a later invoice is a draft", "cust_acme", append(pay("inv_a", 10), pay("inv_draft", 10)...)},
		{"a later invoice owes less", "cust_acme", append(pay("inv_a", 10), pay("inv_b", 120)...)},
	}
	for _, tt := range tests {
		_, err := s.svc.Confirm(ctx, line.ID, tt.customer, tt.split)
		s.True(ierr.IsValidation(err), "%s: %v", tt.name, err)
	}
	payments, err := s.GetStores().PaymentRepo.List(ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), BankTransactionID: lo.ToPtr(line.ID)})
	s.Require().NoError(err)
	s.Empty(payments, "a refused confirm records no payment")
	got, err := s.GetStores().BankTransactionRepo.Get(ctx, line.ID)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, got.ReconciliationStatus)
}

// A payment the processor records as succeeded but fails to apply to the invoice fails the confirm.
func (s *BankTransactionServiceSuite) TestConfirm_PaymentNotApplied() {
	ctx := s.GetContext()
	line, _ := s.seed(100)
	// Another succeeded payment on the invoice in another currency makes the processor's application step fail.
	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
		ID: "pay_eur", IdempotencyKey: "pay_eur", DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_a",
		PaymentMethodType: types.PaymentMethodTypeOffline, Amount: decimal.NewFromInt(1), Currency: "eur",
		PaymentStatus: types.PaymentStatusSucceeded, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	_, err := s.svc.Confirm(ctx, line.ID, "cust_acme", []types.BankTransactionSplitLine{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(10)}})
	s.Require().Error(err)
	got, err := s.GetStores().BankTransactionRepo.Get(ctx, line.ID)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, got.ReconciliationStatus)
}

// Ignore and reopen move a line between pending and ignored; a confirmed line stays put.
func (s *BankTransactionServiceSuite) TestIgnoreAndReopen() {
	ctx := s.GetContext()
	line, _ := s.seed(100)

	ignored, err := s.svc.Ignore(ctx, line.ID, "  bank fee  ")
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusIgnored, ignored.ReconciliationStatus)
	s.Equal("bank fee", ignored.ReconciliationReason)
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []types.BankTransactionSplitLine{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
	s.True(ierr.IsVersionConflict(err), "an ignored line cannot be confirmed: %v", err)

	reopened, err := s.svc.Reopen(ctx, line.ID, "it was a customer")
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, reopened.ReconciliationStatus)
	s.Equal("it was a customer", reopened.ReconciliationReason)
	again, err := s.svc.Reopen(ctx, line.ID, "")
	s.Require().NoError(err)
	s.Equal("it was a customer", again.ReconciliationReason, "reopening a pending line changes nothing")

	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []types.BankTransactionSplitLine{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
	s.Require().NoError(err)
	_, err = s.svc.Ignore(ctx, line.ID, "")
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.svc.Reopen(ctx, line.ID, "")
	s.True(ierr.IsVersionConflict(err), "%v", err)

	// A status neither knows is refused, not overwritten.
	odd := &bankline.BankTransaction{ID: "btxn_odd", IdempotencyKey: "key_odd", FileSHA256: "sha", FileName: "a.csv",
		Amount: decimal.NewFromInt(1), Currency: "usd", Source: types.BankTransactionSourceStatementUpload,
		ReconciliationStatus: types.BankTransactionStatus("archived"), BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{odd}))
	_, err = s.svc.Ignore(ctx, odd.ID, "")
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.svc.Reopen(ctx, odd.ID, "")
	s.True(ierr.IsVersionConflict(err), "%v", err)
}

// ClassifyFile classifies every pending line of the file, across batches.
// The reads behind the transactions list: a tab and its count, the summary, the imported files and a file's progress.
func (s *BankTransactionServiceSuite) TestListAndImports() {
	ctx := s.GetContext()
	imported, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	_, err = s.svc.Ignore(ctx, imported.LineIDs[0], "processor payout")
	s.Require().NoError(err)

	filter := &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter(), View: types.PaymentViewNeedsReview}
	lines, total, err := s.svc.List(ctx, filter)
	s.Require().NoError(err)
	s.Equal(len(imported.LineIDs)-1, total)
	s.Len(lines, total)
	summary, err := s.svc.Summary(ctx, filter)
	s.Require().NoError(err)
	s.Equal(total, summary.Counts[types.PaymentViewNeedsReview])
	s.Equal(1, summary.Counts[types.PaymentViewExcluded])

	_, _, err = s.svc.List(ctx, &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter(), View: "everything"})
	s.True(ierr.IsValidation(err), "%v", err)

	files, count, err := s.svc.ListImports(ctx, types.NewDefaultQueryFilter())
	s.Require().NoError(err)
	s.Equal(1, count)
	s.Equal(imported.FileSHA256, files[0].ContentSHA256)
	progress, err := s.svc.ImportProgress(ctx, imported.FileSHA256)
	s.Require().NoError(err)
	s.Equal(len(imported.LineIDs), progress.Total)
	_, err = s.svc.ImportProgress(ctx, "unknown")
	s.True(ierr.IsNotFound(err), "%v", err)

	got, err := s.svc.Get(ctx, imported.LineIDs[0])
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusIgnored, got.ReconciliationStatus)
}

// A search also finds the lines linked to a customer named like it, or paying an invoice numbered like it, and the
// list, its total and the summary agree.
func (s *BankTransactionServiceSuite) TestListSearchesLinkedCustomersAndInvoices() {
	ctx := s.GetContext()
	line, _ := s.seed(100)
	_, err := s.svc.Confirm(ctx, line.ID, "cust_other", []types.BankTransactionSplitLine{{InvoiceID: "inv_other", Amount: decimal.NewFromInt(100)}})
	s.Require().NoError(err)

	for q, want := range map[string]int{"Othe": 1, "OTHER": 1, "inv-oth": 1, "hooli": 0} {
		filter := &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter(), Q: q}
		lines, total, err := s.svc.List(ctx, filter)
		s.Require().NoError(err)
		s.Equal(want, total, q)
		s.Len(lines, want, q)
		summary, err := s.svc.Summary(ctx, &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter(), Q: q})
		s.Require().NoError(err)
		s.Equal(want, summary.Counts[types.PaymentViewAll], q)
	}
}

// A rematch suggests the split again over the customer's open invoices for the classified pending lines suggested for
// it. A voided invoice drops out; other lines stay.
func (s *BankTransactionServiceSuite) TestRematch() {
	ctx := s.GetContext()
	_, invoices := s.seed(100)
	base := types.GetDefaultBaseModel(ctx)
	classifiedAt := clock.Now().Add(-time.Hour)
	stale := &suggestion.Suggestion{Type: types.SuggestionTypeInvoice, Invoice: &suggestion.InvoiceSuggestion{
		Invoices: []*suggestion.InvoiceCandidate{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}},
		Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 90},
	}}
	suggests := func(customerID string) *suggestion.Suggestion {
		return &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{
			{CustomerID: customerID, Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 95}},
		}}}
	}
	line := func(id string, classifiedAt *time.Time, sugs ...*suggestion.Suggestion) *bankline.BankTransaction {
		return &bankline.BankTransaction{ID: id, IdempotencyKey: id, FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
			Classification: types.MatchClassificationExactMatch, ClassifiedAt: classifiedAt, Suggestions: sugs,
			Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base}
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{
		line("btxn_suggested", &classifiedAt, suggests("cust_acme"), stale),
		line("btxn_other", &classifiedAt, suggests("cust_other"), stale),
		line("btxn_unclassified", nil, suggests("cust_acme")),
	}))

	voided := invoices[0]
	voided.InvoiceStatus = types.InvoiceStatusVoided
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, voided))
	s.Require().NoError(s.svc.Rematch(ctx, []string{voided.ID}))

	invoiceSuggestion := func(id string) (*suggestion.InvoiceSuggestion, types.MatchClassification) {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
		s.Require().NoError(err)
		sug := lo.FindOrElse(got.Suggestions, nil, func(x *suggestion.Suggestion) bool { return x.Type == types.SuggestionTypeInvoice })
		return sug.GetInvoice(), got.Classification
	}
	for _, id := range []string{"btxn_suggested"} {
		inv, classification := invoiceSuggestion(id)
		s.Require().NotNil(inv, id)
		s.Equal([]string{"inv_b"}, lo.Map(inv.Invoices, func(c *suggestion.InvoiceCandidate, _ int) string { return c.InvoiceID }), id)
		s.Equal(types.MatchClassificationExactMatch, classification, id)
	}
	for _, id := range []string{"btxn_other"} {
		inv, _ := invoiceSuggestion(id)
		s.Equal("inv_a", inv.Invoices[0].InvoiceID, "another customer's line keeps its suggestion")
	}
	unclassified, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_unclassified")
	s.Require().NoError(err)
	s.Nil(unclassified.ClassifiedAt, "an unclassified line is left to classify")
}

// failingSuggestedList fails listing the lines suggested for one customer.
type failingSuggestedList struct {
	bankline.Repository
	customerID string
}

func (r *failingSuggestedList) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, error) {
	if filter.SuggestedCustomerID == r.customerID {
		return nil, cockroacherrors.New("list failed")
	}
	return r.Repository.List(ctx, filter)
}

// A rematch that fails for one customer still rematches the others in the batch, and returns the failure.
func (s *BankTransactionServiceSuite) TestRematchCarriesOnPastAFailedCustomer() {
	ctx := s.GetContext()
	_, invoices := s.seed(100)
	base := types.GetDefaultBaseModel(ctx)
	classifiedAt := clock.Now().Add(-time.Hour)
	stale := &suggestion.Suggestion{Type: types.SuggestionTypeInvoice, Invoice: &suggestion.InvoiceSuggestion{
		Invoices: []*suggestion.InvoiceCandidate{{InvoiceID: "inv_gone", Amount: decimal.NewFromInt(100)}},
		Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 90},
	}}
	suggests := &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{
		{CustomerID: "cust_other", Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 95}},
	}}}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_other", IdempotencyKey: "btxn_other", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
		Classification: types.MatchClassificationExactMatch, ClassifiedAt: &classifiedAt, Suggestions: []*suggestion.Suggestion{suggests, stale},
		Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
	}}))

	params := s.params
	params.BankTransactionRepo = &failingSuggestedList{Repository: s.GetStores().BankTransactionRepo, customerID: "cust_acme"}
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())
	ids := lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.ID })
	s.Require().Error(svc.Rematch(ctx, ids), "the failure is returned so the activity retries")

	got, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_other")
	s.Require().NoError(err)
	sug := lo.FindOrElse(got.Suggestions, nil, func(x *suggestion.Suggestion) bool { return x.Type == types.SuggestionTypeInvoice })
	s.Equal([]string{"inv_other"}, lo.Map(sug.GetInvoice().Invoices, func(c *suggestion.InvoiceCandidate, _ int) string { return c.InvoiceID }),
		"the customer after the failed one is still rematched")
}

func (s *BankTransactionServiceSuite) TestClassifyFile() {
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	s.Require().NoError(s.svc.ClassifyFile(ctx, imp.FileSHA256))
	progress, err := s.GetStores().BankTransactionRepo.ImportProgress(ctx, imp.FileSHA256)
	s.Require().NoError(err)
	s.Equal(len(imp.LineIDs), progress.Total)
	s.Equal(progress.Total, progress.Classified)
}
