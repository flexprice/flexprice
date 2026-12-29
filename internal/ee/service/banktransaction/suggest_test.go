package banktransaction

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/alias"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// scriptedCustomers runs the rules-only customer suggestion and replaces the answer for each payer name in ai with
// what an AI answered.
type scriptedCustomers struct {
	suggestion.SuggestionService[*customersuggestion.CustomerRequest]
	ai    map[string]*suggestiondomain.CustomerSuggestion
	calls int
}

func (f *scriptedCustomers) Suggest(ctx context.Context, req *customersuggestion.CustomerRequest) ([]*suggestiondomain.Suggestion, error) {
	f.calls++
	out, err := f.SuggestionService.Suggest(ctx, req)
	for i, s := range out {
		if ai, ok := f.ai[req.Items[i].Name]; ok {
			s.Customer = ai
		}
	}
	return out, err
}

type SuggestSuite struct {
	testutil.BaseServiceTestSuite
	customers *scriptedCustomers
	svc       *bankTransactionService
}

func TestSuggestSuite(t *testing.T) {
	suite.Run(t, new(SuggestSuite))
}

func (s *SuggestSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	st := s.GetStores()
	cfg := s.GetConfig()
	cfg.CustomerMatch.ExistingThreshold = 85
	params := service.ServiceParams{
		Logger: s.GetLogger(), Config: cfg, DB: s.GetDB(),
		CustomerRepo: st.CustomerRepo, InvoiceRepo: st.InvoiceRepo, BankTransactionRepo: st.BankTransactionRepo, AliasRepo: st.AliasRepo,
		SubRepo: st.SubscriptionRepo, WalletRepo: st.WalletRepo, TenantRepo: st.TenantRepo, EnvironmentRepo: st.EnvironmentRepo,
		EntityIntegrationMappingRepo: st.EntityIntegrationMappingRepo, SettingsRepo: st.SettingsRepo, ConnectionRepo: st.ConnectionRepo,
		EventPublisher: s.GetPublisher(), WebhookPublisher: s.GetWebhookPublisher(),
	}
	rules := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), st.AliasRepo, cfg, s.GetLogger())
	s.customers = &scriptedCustomers{SuggestionService: rules, ai: map[string]*suggestiondomain.CustomerSuggestion{}}
	s.svc = NewBankTransactionService(params, s.customers, invoicesuggestion.NewInvoiceSuggestionService()).(*bankTransactionService)
	s.Require().NoError(st.TenantRepo.Create(s.GetContext(), &tenant.Tenant{ID: types.GetTenantID(s.GetContext()), Name: "Kappa Billing"}))
}

func (s *SuggestSuite) customer(id, name string) {
	c := &customer.Customer{ID: id, Name: name, ExternalID: id, EnvironmentID: types.GetEnvironmentID(s.GetContext()),
		BaseModel: types.GetDefaultBaseModel(s.GetContext())}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), c))
}

func (s *SuggestSuite) invoice(customerID, number string, remaining int64, currency string, dueDay int) {
	due := time.Date(2026, 11, dueDay, 0, 0, 0, 0, time.UTC)
	inv := &invoice.Invoice{ID: "inv_" + number, CustomerID: customerID, InvoiceNumber: lo.ToPtr(number), Currency: currency,
		InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending, DueDate: &due,
		AmountDue: decimal.NewFromInt(remaining), AmountRemaining: decimal.NewFromInt(remaining),
		EnvironmentID: types.GetEnvironmentID(s.GetContext()), BaseModel: types.GetDefaultBaseModel(s.GetContext())}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), inv))
}

func (s *SuggestSuite) lines(lines ...*bankline.BankTransaction) []string {
	for i, l := range lines {
		l.IdempotencyKey, l.Currency, l.ValueDate = "key_"+l.ID, lo.CoalesceOrEmpty(l.Currency, "usd"), time.Date(2026, 12, 1, 0, 0, 0, i, time.UTC)
		l.Source, l.ReconciliationStatus = types.BankTransactionSourceStatementUpload, lo.CoalesceOrEmpty(l.ReconciliationStatus, types.BankTransactionStatusPending)
		l.EnvironmentID, l.BaseModel = types.GetEnvironmentID(s.GetContext()), types.GetDefaultBaseModel(s.GetContext())
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(s.GetContext(), lines))
	return lo.Map(lines, func(l *bankline.BankTransaction, _ int) string { return l.ID })
}

func (s *SuggestSuite) aiPick(payerName, customerID string, confidence int) {
	s.customers.ai[payerName] = &suggestiondomain.CustomerSuggestion{Candidates: []*suggestiondomain.CustomerCandidate{
		{CustomerID: customerID, Evidence: &suggestiondomain.SuggestionEvidence{Source: types.SuggestionSourceAI, Confidence: confidence}}}}
}

// One row per classification: the customer comes from an alias, the exact name or an AI pick (a guess below the
// threshold), and the split from the invoice rules.
func (s *SuggestSuite) TestClassify() {
	ctx := s.GetContext()
	for id, name := range map[string]string{
		"cust_acme": "Acme Corp", "cust_beta": "Beta Labs", "cust_gamma": "Gamma Foods", "cust_delta": "Delta Retail",
		"cust_eps": "Epsilon Ltd", "cust_zeta": "Zeta Systems", "cust_eta": "Eta Media", "cust_iota": "Iota Works",
		"cust_kappa": "Kappa Billing",
	} {
		s.customer(id, name)
	}
	s.invoice("cust_acme", "A-1001", 100, "usd", 1)
	s.invoice("cust_beta", "B-2001", 100, "usd", 5)
	s.invoice("cust_beta", "B-2000", 500, "usd", 1)
	s.invoice("cust_gamma", "G-1", 200, "usd", 1)
	s.invoice("cust_gamma", "G-2", 300, "usd", 2)
	s.invoice("cust_delta", "D-1", 100, "usd", 1)
	s.invoice("cust_eps", "E-1", 250, "usd", 2)
	s.invoice("cust_eps", "E-2", 250, "usd", 1)
	s.invoice("cust_zeta", "Z-7001", 100, "eur", 1)
	s.invoice("cust_iota", "IOTA-55501", 300, "usd", 1)
	s.invoice("cust_iota", "IOTA-2", 200, "usd", 2)
	s.Require().NoError(s.GetStores().AliasRepo.Create(ctx, &alias.Alias{ID: "alias_acme", EntityID: "cust_acme",
		EntityType: types.AliasEntityTypeCustomer, ValueNormalized: "acme payments", SourceType: types.AliasSourceBankTransaction,
		SourceID: "btxn_old", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))

	type row struct {
		line           *bankline.BankTransaction
		ai             int // confidence of a scripted AI pick of aiCustomer; 0 for none
		aiCustomer     string
		classification types.MatchClassification
		customerID     string
		split          map[string]int64
		unapplied      int64
	}
	tests := []row{
		{line: &bankline.BankTransaction{ID: "btxn_alias", PayerName: "Acme Payments Ltd.", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationExactMatch, customerID: "cust_acme", split: map[string]int64{"inv_A-1001": 100}},
		{line: &bankline.BankTransaction{ID: "btxn_partial", PayerName: "BETA LABS", Narration: "NEFT CR B-2001", Amount: decimal.NewFromInt(150)},
			classification: types.MatchClassificationPartialPayment, customerID: "cust_beta", split: map[string]int64{"inv_B-2001": 100, "inv_B-2000": 50}},
		{line: &bankline.BankTransaction{ID: "btxn_multiple", PayerName: "GAMMA FOODS", Amount: decimal.NewFromInt(500)},
			classification: types.MatchClassificationMultipleInvoices, customerID: "cust_gamma", split: map[string]int64{"inv_G-1": 200, "inv_G-2": 300}},
		{line: &bankline.BankTransaction{ID: "btxn_over", PayerName: "DELTA RETAIL", Amount: decimal.NewFromInt(400)},
			classification: types.MatchClassificationOverpayment, customerID: "cust_delta", split: map[string]int64{"inv_D-1": 100}, unapplied: 300},
		{line: &bankline.BankTransaction{ID: "btxn_ambiguous", PayerName: "EPSILON LTD", Amount: decimal.NewFromInt(250)},
			classification: types.MatchClassificationAmbiguousMatch, customerID: "cust_eps", split: map[string]int64{"inv_E-2": 250}},
		{line: &bankline.BankTransaction{ID: "btxn_currency", PayerName: "ZETA SYSTEMS", Narration: "INV Z-7001", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationCurrencyMismatch, customerID: "cust_zeta"},
		{line: &bankline.BankTransaction{ID: "btxn_noinvoice", PayerName: "ETA MEDIA", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationNoMatchingInvoice, customerID: "cust_eta"},
		{line: &bankline.BankTransaction{ID: "btxn_digits", PayerName: "IOTA WORKS", Narration: "PAYMENT 55501", Amount: decimal.NewFromInt(300)},
			classification: types.MatchClassificationLikelyMatch, customerID: "cust_iota", split: map[string]int64{"inv_IOTA-55501": 300}},
		{line: &bankline.BankTransaction{ID: "btxn_ai_sure", PayerName: "GAM FDS", Amount: decimal.NewFromInt(300)}, ai: 90, aiCustomer: "cust_gamma",
			classification: types.MatchClassificationExactMatch, customerID: "cust_gamma", split: map[string]int64{"inv_G-2": 300}},
		{line: &bankline.BankTransaction{ID: "btxn_ai_unsure", PayerName: "ACM", Amount: decimal.NewFromInt(100)}, ai: 60, aiCustomer: "cust_acme",
			classification: types.MatchClassificationCustomerUnclear, customerID: "cust_acme", split: map[string]int64{"inv_A-1001": 100}},
		{line: &bankline.BankTransaction{ID: "btxn_unknown", PayerName: "RANDOM PERSON", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationUnknownCustomer},
		{line: &bankline.BankTransaction{ID: "btxn_narration", Narration: "NEFT CR 0042 BETA LABS", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationExactMatch, customerID: "cust_beta", split: map[string]int64{"inv_B-2001": 100}},
		{line: &bankline.BankTransaction{ID: "btxn_payee", Narration: "TRANSFER TO KAPPA BILLING", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationUnknownCustomer},
		{line: &bankline.BankTransaction{ID: "btxn_blank", Amount: decimal.NewFromInt(100)},
			classification: types.MatchClassificationUnknownCustomer},
	}
	for _, tt := range tests {
		if tt.ai > 0 {
			s.aiPick(tt.line.PayerName, tt.aiCustomer, tt.ai)
		}
	}
	ids := s.lines(lo.Map(tests, func(tt row, _ int) *bankline.BankTransaction { return tt.line })...)

	s.Require().NoError(s.svc.classify(ctx, ids))

	for _, tt := range tests {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, tt.line.ID)
		s.Require().NoError(err)
		s.Equal(tt.classification, got.Classification, tt.line.ID)
		s.NotNil(got.ClassifiedAt, tt.line.ID)
		s.Nil(got.CustomerID, "a suggestion never sets the line's customer: %s", tt.line.ID)
		s.Nil(got.Split, "a suggestion never sets the line's split: %s", tt.line.ID)
		invoice := suggestionOf(got, types.SuggestionTypeInvoice).GetInvoice()
		if tt.customerID == "" {
			s.Nil(invoice, tt.line.ID)
			continue
		}
		s.Equal(tt.customerID, suggestionOf(got, types.SuggestionTypeCustomer).GetCustomer().GetBestCustomerID(), tt.line.ID)
		s.Require().NotNil(invoice, tt.line.ID)
		if tt.split == nil {
			s.Empty(invoice.Invoices, tt.line.ID)
			continue
		}
		s.Equal(tt.split, lo.SliceToMap(invoice.Invoices, func(c *suggestiondomain.InvoiceCandidate) (string, int64) { return c.InvoiceID, c.Amount.IntPart() }), tt.line.ID)
		s.Equal(tt.unapplied, invoice.UnappliedAmount.IntPart(), tt.line.ID)
	}
	s.Equal(1, s.customers.calls, "one batch for every line")
}

// Lines not pending, and lines classified before, are left as they are; a retry changes nothing.
func (s *SuggestSuite) TestClassify_LeavesHandledLinesAlone() {
	ctx := s.GetContext()
	s.customer("cust_acme", "Acme Corp")
	before := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ids := s.lines(
		&bankline.BankTransaction{ID: "btxn_classified", PayerName: "ACME CORP", Amount: decimal.NewFromInt(100), ClassifiedAt: &before},
		&bankline.BankTransaction{ID: "btxn_ignored", PayerName: "ACME CORP", Amount: decimal.NewFromInt(100), ReconciliationStatus: types.BankTransactionStatusIgnored},
		&bankline.BankTransaction{ID: "btxn_new", PayerName: "ACME CORP", Amount: decimal.NewFromInt(100)},
	)

	s.Require().NoError(s.svc.classify(ctx, ids))
	s.Require().NoError(s.svc.classify(ctx, ids))

	s.Equal(1, s.customers.calls, "the retry finds nothing left to classify")
	for id, want := range map[string]types.MatchClassification{
		"btxn_classified": "", "btxn_ignored": "", "btxn_new": types.MatchClassificationNoMatchingInvoice,
	} {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(want, got.Classification, id)
	}
}

// An alias of a customer that is no longer published does not resolve; the payer's exact name does.
func (s *SuggestSuite) TestClassify_AliasOfAnArchivedCustomerFallsBack() {
	ctx := s.GetContext()
	s.customer("cust_gone", "Gone Corp")
	gone, err := s.GetStores().CustomerRepo.Get(ctx, "cust_gone")
	s.Require().NoError(err)
	gone.Status = types.StatusArchived
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, gone))
	s.customer("cust_kept", "Kept Payments")
	s.Require().NoError(s.GetStores().AliasRepo.Create(ctx, &alias.Alias{ID: "alias_gone", EntityID: "cust_gone",
		EntityType: types.AliasEntityTypeCustomer, ValueNormalized: "kept payments", SourceType: types.AliasSourceBankTransaction,
		SourceID: "btxn_old", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
	ids := s.lines(&bankline.BankTransaction{ID: "btxn_kept", PayerName: "Kept Payments", Amount: decimal.NewFromInt(100)})

	s.Require().NoError(s.svc.classify(ctx, ids))

	got, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_kept")
	s.Require().NoError(err)
	s.Equal("cust_kept", suggestionOf(got, types.SuggestionTypeCustomer).GetCustomer().GetBestCustomerID(), "the exact name resolves once the alias does not")
}

func suggestionOf(line *bankline.BankTransaction, t types.SuggestionType) *suggestiondomain.Suggestion {
	return lo.FindOrElse(line.Suggestions, nil, func(s *suggestiondomain.Suggestion) bool { return s.Type == t })
}
