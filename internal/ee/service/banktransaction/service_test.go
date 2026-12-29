package banktransaction

import (
	"errors"
	"strings"
	"testing"

	cockroacherrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alias"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/domain/tenant"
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
	svc BankTransactionService
}

func TestBankTransactionServiceSuite(t *testing.T) {
	suite.Run(t, new(BankTransactionServiceSuite))
}

func (s *BankTransactionServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	st := s.GetStores()
	cfg := s.GetConfig()
	cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagTransactions: {Enabled: true}}
	params := service.ServiceParams{
		Logger: s.GetLogger(), Config: cfg, DB: s.GetDB(),
		CustomerRepo: st.CustomerRepo, InvoiceRepo: st.InvoiceRepo, PaymentRepo: st.PaymentRepo,
		BankTransactionRepo: st.BankTransactionRepo, AliasRepo: st.AliasRepo, SubRepo: st.SubscriptionRepo,
		PlanRepo: st.PlanRepo, PriceRepo: st.PriceRepo, EventRepo: st.EventRepo, MeterRepo: st.MeterRepo,
		EntitlementRepo: st.EntitlementRepo, EnvironmentRepo: st.EnvironmentRepo, SettingsRepo: st.SettingsRepo,
		FeatureRepo: st.FeatureRepo, TenantRepo: st.TenantRepo, UserRepo: st.UserRepo, AuthRepo: st.AuthRepo,
		WalletRepo: st.WalletRepo, ConnectionRepo: st.ConnectionRepo, CheckoutSessionRepo: st.CheckoutSessionRepo,
		EntityIntegrationMappingRepo: st.EntityIntegrationMappingRepo,
		EventPublisher:               s.GetPublisher(), WebhookPublisher: s.GetWebhookPublisher(),
	}
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), st.AliasRepo, s.GetConfig(), s.GetLogger())
	s.svc = NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())
	s.Require().NoError(st.TenantRepo.Create(s.GetContext(), &tenant.Tenant{ID: types.GetTenantID(s.GetContext()), Name: "Kappa Billing"}))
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

// The same bytes read under another date order are other lines of the same file: they share its hash, so a
// classification run for the file cannot be one per hash.
func (s *BankTransactionServiceSuite) TestImportStatement_SameFileOtherDateOrderAddsLines() {
	ctx := s.GetContext()
	csv := []byte("Date,Description,Credit\n04/05/2026,ACH CREDIT NIMBUS LOGISTICS,100.00\n")
	first, err := s.svc.ImportStatement(ctx, &bankline.StatementImportRequest{
		FileName: "a.csv", Data: csv, DateOrder: types.StatementDateOrderMonthFirst, Currency: "USD",
	})
	s.Require().NoError(err)
	again, err := s.svc.ImportStatement(ctx, &bankline.StatementImportRequest{
		FileName: "a.csv", Data: csv, DateOrder: types.StatementDateOrderDayFirst, Currency: "USD",
	})
	s.Require().NoError(err)
	s.Equal(first.FileSHA256, again.FileSHA256)
	s.Len(again.LineIDs, 1, "the other reading is a new line")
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
	tests := []struct {
		name    string
		csv     string
		mapping types.StatementMapping
		// missing is what the refusal's details hold; empty when the preview succeeds.
		missing []string
		// want is what the merged mapping binds for the listed columns; "" is unbound.
		want      types.StatementMapping
		amount    string
		narration string
		// status is the row's status; empty is new.
		status types.StatementRowStatus
		// sameKeyAs is another mapping that must give the row the same idempotency key.
		sameKeyAs types.StatementMapping
	}{
		{
			name:    "nothing sent: detection lacks the date",
			csv:     "Txn Posted On,Description,Cr Amount\n20/11/2026,WIRE IN HOOLI,100.00\n",
			missing: []string{`"missing_columns":["date"]`, `"headers":["Txn Posted On","Description","Cr Amount"]`},
		},
		{
			name:      "a sent date, the rest detected",
			csv:       "Txn Posted On,Description,Cr Amount\n20/11/2026,WIRE IN HOOLI,100.00\n",
			mapping:   types.StatementMapping{types.StatementColumnDate: "Txn Posted On"},
			want:      types.StatementMapping{types.StatementColumnDate: "Txn Posted On", types.StatementColumnNarration: "Description", types.StatementColumnCredit: "Cr Amount"},
			amount:    "100",
			narration: "WIRE IN HOOLI",
		},
		{
			name: "a sent column wins; an empty value leaves the detected column bound",
			csv:  "Txn Posted On,Description,Cr Amount,Remarks\n20/11/2026,WIRE IN HOOLI,100.00,REF 1\n",
			mapping: types.StatementMapping{
				types.StatementColumnDate: "Txn Posted On", types.StatementColumnNarration: "Remarks", types.StatementColumnCredit: "",
			},
			want:      types.StatementMapping{types.StatementColumnNarration: "Remarks", types.StatementColumnCredit: "Cr Amount"},
			narration: "REF 1",
		},
		{
			name: "an empty binding is not sent, so the row keeps its key",
			csv:  "Date,Description,Credit,Reference\n2026-11-20,WIRE,100.00,ACME\n",
			mapping: types.StatementMapping{
				types.StatementColumnDate: "Date", types.StatementColumnNarration: "Description", types.StatementColumnCredit: "Credit",
				types.StatementColumnPayer: "Reference", types.StatementColumnReference: "",
			},
			want: types.StatementMapping{types.StatementColumnReference: ""},
			sameKeyAs: types.StatementMapping{
				types.StatementColumnDate: "Date", types.StatementColumnNarration: "Description", types.StatementColumnCredit: "Credit",
				types.StatementColumnPayer: "Reference",
			},
		},
		{
			name: "a sent signed amount drops the detected credit",
			csv:  "Date,Description,Credit,Actual Amount\n2026-11-20,ACME,10.00,100.00\n",
			mapping: types.StatementMapping{
				types.StatementColumnDate: "Date", types.StatementColumnNarration: "Description", types.StatementColumnAmount: "Actual Amount",
			},
			want:   types.StatementMapping{types.StatementColumnCredit: ""},
			amount: "100",
		},
		{
			name:    "a sent debit keeps the detected credit",
			csv:     "Date,Description,Credit,Money Spent\n2026-11-20,ACME,100.00,\n",
			mapping: types.StatementMapping{types.StatementColumnDebit: "Money Spent"},
			want:    types.StatementMapping{types.StatementColumnCredit: "Credit", types.StatementColumnDebit: "Money Spent"},
			amount:  "100",
		},
		{
			name:    "a sent credit keeps the detected debit",
			csv:     "Date,Description,Money In,Debit\n2026-11-20,ACME,,50.00\n",
			mapping: types.StatementMapping{types.StatementColumnCredit: "Money In"},
			want:    types.StatementMapping{types.StatementColumnCredit: "Money In", types.StatementColumnDebit: "Debit"},
			amount:  "-50",
			status:  types.StatementRowStatusDebitIgnored,
		},
		{
			name:    "a sent credit drops the detected signed amount",
			csv:     "Date,Description,Amount,Money In\n2026-11-20,ACME,-5.00,100.00\n",
			mapping: types.StatementMapping{types.StatementColumnCredit: "Money In"},
			want:    types.StatementMapping{types.StatementColumnCredit: "Money In", types.StatementColumnAmount: ""},
			amount:  "100",
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			got, err := preview(tt.csv, tt.mapping)
			if len(tt.missing) > 0 {
				s.Require().True(ierr.IsValidation(err), "%v", err)
				var payloads []string
				for _, d := range cockroacherrors.GetAllSafeDetails(err) {
					payloads = append(payloads, d.SafeDetails...)
				}
				for _, m := range tt.missing {
					s.Contains(strings.Join(payloads, " "), m)
				}
				return
			}
			s.Require().NoError(err)
			s.Require().Len(got.Rows, 1)
			s.Equal(lo.Ternary(tt.status == "", types.StatementRowStatusNew, tt.status), got.Rows[0].Status)
			for column, header := range tt.want {
				s.Equal(header, got.Mapping[column], column)
			}
			if tt.amount != "" {
				s.True(decimal.RequireFromString(got.Rows[0].Amount).Equal(decimal.RequireFromString(tt.amount)), got.Rows[0].Amount)
			}
			if tt.narration != "" {
				s.Equal(tt.narration, got.Rows[0].Narration)
			}
			if tt.sameKeyAs != nil {
				other, err := preview(tt.csv, tt.sameKeyAs)
				s.Require().NoError(err)
				s.Equal(other.Rows[0].IdempotencyKey, got.Rows[0].IdempotencyKey)
			}
		})
	}
}

// Every Cash application route is refused while the environment's transactions feature is off: an override in the
// environment's settings wins, else the global default.
func (s *BankTransactionServiceSuite) TestEveryRouteIsForbiddenWhileDisabled() {
	ctx := s.GetContext()
	line, _ := s.seed(100)
	params := s.svc.(*bankTransactionService).ServiceParams
	csv := []byte("Date,Description,Credit\n2026-11-20,WIRE IN HOOLI,100.00\n")
	calls := map[string]func(BankTransactionService) error{
		"list": func(svc BankTransactionService) error {
			_, _, err := svc.List(ctx, &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter()})
			return err
		},
		"summary": func(svc BankTransactionService) error {
			_, err := svc.Summary(ctx, &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter()})
			return err
		},
		"get": func(svc BankTransactionService) error { _, err := svc.Get(ctx, line.ID); return err },
		"confirm": func(svc BankTransactionService) error {
			_, err := svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
			return err
		},
		"ignore": func(svc BankTransactionService) error { _, err := svc.Ignore(ctx, line.ID, "dup"); return err },
		"reopen": func(svc BankTransactionService) error { _, err := svc.Reopen(ctx, line.ID, "back"); return err },
		"preview import": func(svc BankTransactionService) error {
			_, err := svc.PreviewImport(ctx, &bankline.StatementImportRequest{FileName: "a.csv", Data: csv, Currency: "USD"})
			return err
		},
		"commit import": func(svc BankTransactionService) error {
			_, err := svc.ImportStatement(ctx, &bankline.StatementImportRequest{FileName: "a.csv", Data: csv, Currency: "USD"})
			return err
		},
		"list imports": func(svc BankTransactionService) error {
			_, _, err := svc.ListImports(ctx, types.NewDefaultQueryFilter())
			return err
		},
		"import progress": func(svc BankTransactionService) error { _, err := svc.ImportProgress(ctx, line.FileSHA256); return err },
		"retry matching": func(svc BankTransactionService) error {
			_, err := svc.RetryMatching(ctx, line.FileSHA256, false)
			return err
		},
	}
	withDefault := func(on bool) BankTransactionService {
		cfg := *params.Config
		cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagTransactions: {Enabled: on}}
		p := params
		p.Config = &cfg
		return NewBankTransactionService(p, nil, nil)
	}
	override := func(on bool) {
		_, err := service.NewSettingsService(params).UpdateSettingByKey(ctx, types.SettingKeyTransactionsConfig,
			&dto.UpdateSettingRequest{Value: map[string]interface{}{"enabled": on}})
		s.Require().NoError(err)
	}

	off := withDefault(false)
	for name, call := range calls {
		err := call(off)
		s.Require().True(ierr.IsPermissionDenied(err), "%s: %v", name, err)
		s.Equal("Cash application is not enabled for this environment. Ask an administrator to turn it on in Settings.",
			cockroacherrors.FlattenHints(err), name)
		var payloads []string
		for _, d := range cockroacherrors.GetAllSafeDetails(err) {
			payloads = append(payloads, d.SafeDetails...)
		}
		s.Contains(strings.Join(payloads, " "), `"feature":"transactions"`, name)
	}
	got, err := s.GetStores().BankTransactionRepo.Get(ctx, line.ID)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, got.ReconciliationStatus, "nothing is written while disabled")

	on := withDefault(true)
	s.False(ierr.IsPermissionDenied(calls["list"](on)), "the global default turns it on")
	override(false)
	s.True(ierr.IsPermissionDenied(calls["list"](on)), "an environment's enabled false wins over the global default")
	override(true)
	for name, call := range calls {
		s.False(ierr.IsPermissionDenied(call(off)), "an environment's enabled true wins over the global default: %s", name)
	}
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
	chosen := []bankline.Line{
		{InvoiceID: "inv_b", Amount: decimal.NewFromInt(100)},
		{InvoiceID: "inv_a", Amount: decimal.NewFromInt(60)},
	}

	got, err := s.svc.Confirm(ctx, line.ID, "cust_acme", chosen)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusConfirmed, got.ReconciliationStatus)
	s.Equal("cust_acme", lo.FromPtr(got.CustomerID))
	s.True(decimal.NewFromInt(90).Equal(got.Split.UnappliedAmount), got.Split.UnappliedAmount.String())
	s.Equal("Acme", got.Split.CustomerName)
	s.Equal([]string{"INV-B", "INV-A"}, lo.Map(got.Split.Lines, func(l bankline.Line, _ int) string { return l.InvoiceNumber }))
	s.Empty(chosen[0].InvoiceNumber, "the request's lines are left as sent")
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
	again, err := s.svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{chosen[1], chosen[0]})
	s.Require().NoError(err)
	s.Equal(got.ConfirmedAt, again.ConfirmedAt)
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", chosen[:1])
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{chosen[1], chosen[1]})
	s.True(ierr.IsVersionConflict(err), "naming a stored invoice twice is another choice: %v", err)
	payments, err = s.GetStores().PaymentRepo.List(ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), BankTransactionID: lo.ToPtr(line.ID)})
	s.Require().NoError(err)
	s.Len(payments, 2, "a repeated confirm pays nothing more")
}

// Confirming a payer learns its full name, and the name less its rail prefixes unless that already names someone else:
// "FACTORY" after "CARD FACTORY LTD" still goes to Factory, "IMPS OPTI LABS" after "NEFT OPTI LABS" goes to the
// confirmed customer, and another customer's alias is never taken over.
func (s *BankTransactionServiceSuite) TestConfirm_LearnsTheFullPayerName() {
	ctx := s.GetContext()
	s.seed(100)
	base := types.GetDefaultBaseModel(ctx)
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: "cust_factory", Name: "Factory", ExternalID: "factory", BaseModel: base}))
	s.Require().NoError(s.GetStores().AliasRepo.Create(ctx, &alias.Alias{ID: "alias_quill", EntityID: "cust_other", EntityType: types.AliasEntityTypeCustomer,
		ValueNormalized: "quill ink", SourceType: types.AliasSourceBankTransaction, SourceID: "btxn_old", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: base}))
	lines := []*bankline.BankTransaction{
		{ID: "btxn_card", PayerName: "CARD FACTORY LTD"}, {ID: "btxn_neft", PayerName: "NEFT OPTI LABS"}, {ID: "btxn_rtgs", PayerName: "RTGS QUILL INK"},
		{ID: "btxn_factory", PayerName: "FACTORY"}, {ID: "btxn_imps", PayerName: "IMPS OPTI LABS"},
	}
	for _, l := range lines {
		l.IdempotencyKey, l.FileSHA256, l.FileName, l.Amount, l.Currency = "key_"+l.ID, "sha", "a.csv", decimal.NewFromInt(100), "usd"
		l.Source, l.ReconciliationStatus, l.BaseModel = types.BankTransactionSourceStatementUpload, types.BankTransactionStatusPending, base
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, lines))

	for _, l := range lines[:3] {
		_, err := s.svc.Confirm(ctx, l.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(30)}})
		s.Require().NoError(err, l.ID)
	}
	// A retry of the same choice learns nothing twice.
	_, err := s.svc.Confirm(ctx, "btxn_neft", "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(30)}})
	s.Require().NoError(err)
	keys := []string{"card factory", "factory", "neft opti labs", "opti labs", "rtgs quill ink", "quill ink"}
	learned, err := s.GetStores().AliasRepo.Find(ctx, types.AliasEntityTypeCustomer, keys)
	s.Require().NoError(err)
	s.Equal(map[string]string{"card factory": "cust_acme", "neft opti labs": "cust_acme", "opti labs": "cust_acme",
		"rtgs quill ink": "cust_acme", "quill ink": "cust_other"}, learned)
	_, count, err := s.GetStores().AliasRepo.List(ctx, &types.AliasFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Equal(5, count, "one row per learned key, the retry adds none")

	s.Require().NoError(s.svc.(*bankTransactionService).classify(ctx, []string{"btxn_factory", "btxn_imps"}))
	for id, want := range map[string]string{"btxn_factory": "cust_factory", "btxn_imps": "cust_acme"} {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(want, suggestionOf(got, types.SuggestionTypeCustomer).GetCustomer().GetBestCustomerID(), id)
	}
}

func (s *BankTransactionServiceSuite) TestConfirm_Refuses() {
	ctx := s.GetContext()
	line, _ := s.seed(150)
	pay := func(invoiceID string, amount int64) []bankline.Line {
		return []bankline.Line{{InvoiceID: invoiceID, Amount: decimal.NewFromInt(amount)}}
	}
	tests := []struct {
		name     string
		customer string
		split    []bankline.Line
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

	_, err := s.svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(10)}})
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
	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
	s.True(ierr.IsVersionConflict(err), "an ignored line cannot be confirmed: %v", err)

	reopened, err := s.svc.Reopen(ctx, line.ID, "it was a customer")
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusPending, reopened.ReconciliationStatus)
	s.Equal("it was a customer", reopened.ReconciliationReason)
	again, err := s.svc.Reopen(ctx, line.ID, "")
	s.Require().NoError(err)
	s.Equal("it was a customer", again.ReconciliationReason, "reopening a pending line changes nothing")

	_, err = s.svc.Confirm(ctx, line.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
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
	_, err := s.svc.Confirm(ctx, line.ID, "cust_other", []bankline.Line{{InvoiceID: "inv_other", Amount: decimal.NewFromInt(100)}})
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

	// An archived customer stays searchable; a deleted invoice does not.
	s.Require().NoError(s.GetStores().CustomerRepo.UpdateStatus(ctx, "cust_other", types.StatusArchived))
	s.Require().NoError(s.GetStores().InvoiceRepo.Delete(ctx, "inv_other"))
	for q, want := range map[string]int{"Othe": 1, "inv-oth": 0} {
		_, total, err := s.svc.List(ctx, &types.BankTransactionFilter{QueryFilter: types.NewDefaultQueryFilter(), Q: q})
		s.Require().NoError(err)
		s.Equal(want, total, q)
	}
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

// A retry puts the file's suggestion_failed lines back to unclassified so matching runs for them again. Lines a
// person decided, and lines with another classification, keep what they have. A second retry while those lines wait
// on the run resets nothing; a file with nothing to retry is refused.
func (s *BankTransactionServiceSuite) TestRetryMatching() {
	s.WithEnvironment("env_retry")
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	s.Require().Greater(len(imp.LineIDs), 3)
	ignored, classified, confirmed := imp.LineIDs[0], imp.LineIDs[1], imp.LineIDs[2]
	_, err = s.svc.Ignore(ctx, ignored, "processor payout")
	s.Require().NoError(err)
	repo := s.GetStores().BankTransactionRepo
	line, err := repo.Get(ctx, classified)
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Classify(types.MatchClassificationUnknownCustomer, line.CreatedAt).Build()))
	s.Require().NoError(s.svc.MarkSuggestionFailed(ctx, imp.FileSHA256))
	line, err = repo.Get(ctx, confirmed)
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Confirm("cust_1", &bankline.Split{}, "user_1", line.CreatedAt).Build()))

	reset, err := s.svc.RetryMatching(ctx, imp.FileSHA256, false)
	s.Require().NoError(err)
	s.Equal(len(imp.LineIDs)-3, reset)
	for _, id := range imp.LineIDs[3:] {
		got, err := repo.Get(ctx, id)
		s.Require().NoError(err)
		s.Nil(got.ClassifiedAt, id)
		s.Empty(got.Classification, id)
	}
	kept, err := repo.Get(ctx, classified)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationUnknownCustomer, kept.Classification)
	decided, err := repo.Get(ctx, confirmed)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationSuggestionFailed, decided.Classification, "a confirmed line is never reset")
	setAside, err := repo.Get(ctx, ignored)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusIgnored, setAside.ReconciliationStatus)

	reset, err = s.svc.RetryMatching(ctx, imp.FileSHA256, false)
	s.Require().NoError(err, "a second retry while the lines wait on the run is not an error")
	s.Zero(reset)

	s.Require().NoError(s.svc.ClassifyFile(ctx, imp.FileSHA256))
	_, err = s.svc.RetryMatching(ctx, imp.FileSHA256, false)
	s.True(ierr.IsValidation(err), "nothing failed matching: %v", err)
	_, err = s.svc.RetryMatching(ctx, "no-such-file", false)
	s.True(ierr.IsNotFound(err), "%v", err)
}

// Matching again with all_pending resets every pending line no person has handled, whatever matching made of it, and
// leaves confirmed, ignored and person-edited lines as they are.
func (s *BankTransactionServiceSuite) TestRetryMatching_AllPending() {
	s.WithEnvironment("env_retry")
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	s.Require().Greater(len(imp.LineIDs), 4)
	matched, edited, confirmed, ignored := imp.LineIDs[0], imp.LineIDs[1], imp.LineIDs[2], imp.LineIDs[3]
	repo := s.GetStores().BankTransactionRepo
	at := clock.Now()
	candidate := &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{}}
	line, err := repo.Get(ctx, matched)
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Classify(types.MatchClassificationCustomerUnclear, at, candidate).Build()))
	line, err = repo.Get(ctx, edited)
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Classify(types.MatchClassificationUnknownCustomer, at).WithCustomerID(lo.ToPtr("cust_1")).Build()))
	line, err = repo.Get(ctx, confirmed)
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Confirm("cust_1", &bankline.Split{}, "user_1", at).Build()))
	_, err = s.svc.Ignore(ctx, ignored, "processor payout")
	s.Require().NoError(err)
	s.Require().NoError(s.svc.MarkSuggestionFailed(ctx, imp.FileSHA256))

	reset, err := s.svc.RetryMatching(ctx, imp.FileSHA256, true)
	s.Require().NoError(err)
	s.Equal(len(imp.LineIDs)-3, reset, "the matched line and every failed one")
	got, err := repo.Get(ctx, matched)
	s.Require().NoError(err)
	s.Empty(got.Classification)
	s.Nil(got.ClassifiedAt)
	s.Empty(got.Suggestions, "an old suggestion does not outlive the reset")
	kept, err := repo.Get(ctx, edited)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationUnknownCustomer, kept.Classification, "a line a person edited is left alone")
	decided, err := repo.Get(ctx, confirmed)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusConfirmed, decided.ReconciliationStatus, "a confirmed line is left alone")
	s.Equal(lo.ToPtr("cust_1"), decided.CustomerID)
	setAside, err := repo.Get(ctx, ignored)
	s.Require().NoError(err)
	s.Equal(types.BankTransactionStatusIgnored, setAside.ReconciliationStatus)

	// Without all_pending only failed lines are reset: the matched line keeps what matching made of it.
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(got).Classify(types.MatchClassificationCustomerUnclear, at).Build()))
	s.Require().NoError(s.svc.MarkSuggestionFailed(ctx, imp.FileSHA256))
	reset, err = s.svc.RetryMatching(ctx, imp.FileSHA256, false)
	s.Require().NoError(err)
	s.Equal(len(imp.LineIDs)-4, reset)
	got, err = repo.Get(ctx, matched)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationCustomerUnclear, got.Classification)
}

// A file whose every pending line a person handled has nothing to match again.
func (s *BankTransactionServiceSuite) TestRetryMatching_AllPendingNothingToMatch() {
	s.WithEnvironment("env_retry")
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, &bankline.StatementImportRequest{
		FileName: "one.csv", Data: []byte("Date,Description,Credit\n2026-11-20,WIRE IN HOOLI,100.00\n"), Currency: "USD",
	})
	s.Require().NoError(err)
	s.Require().Len(imp.LineIDs, 1)
	repo := s.GetStores().BankTransactionRepo
	line, err := repo.Get(ctx, imp.LineIDs[0])
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Classify(types.MatchClassificationUnknownCustomer, clock.Now()).WithCustomerID(lo.ToPtr("cust_1")).Build()))

	_, err = s.svc.RetryMatching(ctx, imp.FileSHA256, true)
	s.Require().True(ierr.IsValidation(err), "%v", err)
	s.Equal([]string{"Every line of this statement was already handled by a person, so there is nothing to match again."}, cockroacherrors.GetAllHints(err))
}

// A retry whose run cannot start is refused, and every line it reset goes back to what it was, so none waits on a run
// that never comes.
func (s *BankTransactionServiceSuite) TestRetryMatching_StartFailure() {
	s.WithEnvironment("env_retry")
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	repo := s.GetStores().BankTransactionRepo
	line, err := repo.Get(ctx, imp.LineIDs[0])
	s.Require().NoError(err)
	s.Require().NoError(repo.Update(ctx, bankline.NewBuilder(line).Classify(types.MatchClassificationCustomerUnclear, clock.Now()).Build()))
	s.Require().NoError(s.svc.MarkSuggestionFailed(ctx, imp.FileSHA256))
	startErr = errors.New("temporal unavailable")
	s.T().Cleanup(func() { startErr = nil })

	for _, allPending := range []bool{false, true} {
		_, err = s.svc.RetryMatching(ctx, imp.FileSHA256, allPending)
		s.True(ierr.IsServiceUnavailable(err), "all_pending %v: %v", allPending, err)
		for i, id := range imp.LineIDs {
			got, err := repo.Get(ctx, id)
			s.Require().NoError(err)
			want := types.MatchClassificationSuggestionFailed
			if i == 0 {
				want = types.MatchClassificationCustomerUnclear
			}
			s.Equal(want, got.Classification, "all_pending %v: %s", allPending, id)
			s.NotNil(got.ClassifiedAt, id)
		}
	}
}

// When suggesting fails, the file's lines still unclassified are left to a person: marked suggestion_failed with no
// suggestion, in Needs review, and the file reads as fully classified. A line already classified or set aside keeps
// what it has.
func (s *BankTransactionServiceSuite) TestMarkSuggestionFailed() {
	ctx := s.GetContext()
	imp, err := s.svc.ImportStatement(ctx, s.upload("nov-1.csv", readStatementFixture(s.T(), "acme-sandbox-statement-nov-1.csv")))
	s.Require().NoError(err)
	s.Require().Greater(len(imp.LineIDs), 2)
	ignored, classified := imp.LineIDs[0], imp.LineIDs[1]
	_, err = s.svc.Ignore(ctx, ignored, "processor payout")
	s.Require().NoError(err)
	line, err := s.GetStores().BankTransactionRepo.Get(ctx, classified)
	s.Require().NoError(err)
	s.Require().NoError(s.GetStores().BankTransactionRepo.Update(ctx,
		bankline.NewBuilder(line).Classify(types.MatchClassificationUnknownCustomer, line.CreatedAt).Build()))

	s.Require().NoError(s.svc.MarkSuggestionFailed(ctx, imp.FileSHA256))

	failed, total, err := s.svc.List(ctx, &types.BankTransactionFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		View:            types.PaymentViewNeedsReview,
		Classifications: []types.MatchClassification{types.MatchClassificationSuggestionFailed},
	})
	s.Require().NoError(err)
	s.Equal(len(imp.LineIDs)-2, total)
	for _, l := range failed {
		s.NotNil(l.ClassifiedAt, l.ID)
		s.Empty(l.Suggestions, l.ID)
		s.NotContains([]string{ignored, classified}, l.ID)
	}
	kept, err := s.svc.Get(ctx, classified)
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationUnknownCustomer, kept.Classification)
	setAside, err := s.svc.Get(ctx, ignored)
	s.Require().NoError(err)
	s.Nil(setAside.ClassifiedAt)

	progress, err := s.svc.ImportProgress(ctx, imp.FileSHA256)
	s.Require().NoError(err)
	s.Equal(progress.Total, progress.Classified, "the file reads as done")
	s.Equal(len(imp.LineIDs)-2, progress.Classifications[types.MatchClassificationSuggestionFailed])
}
