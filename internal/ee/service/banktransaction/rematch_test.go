package banktransaction

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	agentsuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func customerSuggestionFor(customerID string) *suggestion.Suggestion {
	return &suggestion.Suggestion{
		Type: types.SuggestionTypeCustomer,
		Customer: &suggestion.CustomerSuggestion{
			Candidates: []*suggestion.CustomerCandidate{
				{
					CustomerID: customerID,
					Evidence:   &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 95},
				},
			},
		},
	}
}

func staleInvoiceSuggestion(invoiceID string, amount int64) *suggestion.Suggestion {
	return &suggestion.Suggestion{
		Type: types.SuggestionTypeInvoice,
		Invoice: &suggestion.InvoiceSuggestion{
			Invoices: []*suggestion.InvoiceCandidate{
				{InvoiceID: invoiceID, Amount: decimal.NewFromInt(amount)},
			},
			Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 90},
		},
	}
}

type spyingBankTransactionRepo struct {
	bankline.Repository
	mu              sync.Mutex
	updateCalls     int
	beforeForUpdate func(ctx context.Context, id string)
}

func (r *spyingBankTransactionRepo) GetForUpdate(ctx context.Context, id string) (*bankline.BankTransaction, error) {
	if r.beforeForUpdate != nil {
		r.beforeForUpdate(ctx, id)
	}
	return r.Repository.GetForUpdate(ctx, id)
}

func (r *spyingBankTransactionRepo) Update(ctx context.Context, line *bankline.BankTransaction) error {
	r.mu.Lock()
	r.updateCalls++
	r.mu.Unlock()
	return r.Repository.Update(ctx, line)
}

type spyingInvoiceRepo struct {
	invoice.Repository
	mu               sync.Mutex
	listByCustomer   map[string]int
	failCustomerID   string
	onCustomerListed func(ctx context.Context, customerID string)
}

func (r *spyingInvoiceRepo) List(ctx context.Context, filter *types.InvoiceFilter) ([]*invoice.Invoice, error) {
	if filter != nil && filter.CustomerID != "" {
		r.mu.Lock()
		if r.listByCustomer == nil {
			r.listByCustomer = map[string]int{}
		}
		r.listByCustomer[filter.CustomerID]++
		r.mu.Unlock()
		if filter.CustomerID == r.failCustomerID {
			return nil, errors.New("invoice list failed")
		}
		if r.onCustomerListed != nil {
			r.onCustomerListed(ctx, filter.CustomerID)
		}
	}
	return r.Repository.List(ctx, filter)
}

type spyingInvoiceSuggester struct {
	agentsuggestion.SuggestionService[*invoicesuggestion.InvoiceRequest]
	batchSizes []int
}

func (s *spyingInvoiceSuggester) Suggest(ctx context.Context, req *invoicesuggestion.InvoiceRequest) ([]*suggestion.Suggestion, error) {
	s.batchSizes = append(s.batchSizes, len(req.Items))
	return s.SuggestionService.Suggest(ctx, req)
}

func (s *BankTransactionServiceSuite) serviceParams() service.ServiceParams {
	return s.svc.(*bankTransactionService).ServiceParams
}

func (s *BankTransactionServiceSuite) TestRematch_Transitions() {
	tests := []struct {
		name               string
		setup              func(ctx context.Context) (lineID string)
		wantClassification types.MatchClassification
		wantInvoiceIDs     []string
	}{
		{
			name: "finalizing a new invoice moves no_matching_invoice to exact_match",
			setup: func(ctx context.Context) string {
				past := clock.Now().Add(-time.Hour)
				base := types.GetDefaultBaseModel(ctx)
				base.CreatedAt, base.UpdatedAt = past, past
				s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
					ID: "cust_fin", Name: "FinCo", ExternalID: "fin", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
				}))
				noInv := &suggestion.Suggestion{
					Type: types.SuggestionTypeInvoice,
					Invoice: &suggestion.InvoiceSuggestion{
						Invoices: []*suggestion.InvoiceCandidate{},
						Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 0, Reason: "No open invoice"},
					},
				}
				s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
					ID: "btxn_fin", IdempotencyKey: "btxn_fin", FileSHA256: "sha", Amount: decimal.NewFromInt(250), Currency: "usd",
					Classification: types.MatchClassificationNoMatchingInvoice, ClassifiedAt: &past,
					Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_fin"), noInv},
					Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
				}}))
				s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
					ID: "inv_new", InvoiceNumber: lo.ToPtr("INV-NEW"), CustomerID: "cust_fin", Currency: "usd",
					InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
					AmountDue: decimal.NewFromInt(250), AmountRemaining: decimal.NewFromInt(250), BaseModel: base,
				}))
				return "btxn_fin"
			},
			wantClassification: types.MatchClassificationExactMatch,
			wantInvoiceIDs:     []string{"inv_new"},
		},
		{
			name: "voiding an invoice drops it from the suggestion",
			setup: func(ctx context.Context) string {
				_, invoices := s.seed(100)
				past := clock.Now().Add(-time.Hour)
				base := types.GetDefaultBaseModel(ctx)
				base.CreatedAt, base.UpdatedAt = past, past
				s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
					ID: "btxn_void", IdempotencyKey: "btxn_void", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
					Classification: types.MatchClassificationExactMatch, ClassifiedAt: &past,
					Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_acme"), staleInvoiceSuggestion("inv_a", 100)},
					Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
				}}))
				voided := invoices[0]
				voided.InvoiceStatus = types.InvoiceStatusVoided
				voided.UpdatedAt = past
				s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, voided))
				return "btxn_void"
			},
			wantClassification: types.MatchClassificationExactMatch,
			wantInvoiceIDs:     []string{"inv_b"},
		},
		{
			name: "confirming a bank line drops the paid invoice from a sibling pending line",
			setup: func(ctx context.Context) string {
				firstLine, _ := s.seed(100)
				past := clock.Now().Add(-time.Hour)
				base := types.GetDefaultBaseModel(ctx)
				base.CreatedAt, base.UpdatedAt = past, past
				s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
					ID: "btxn_sibling", IdempotencyKey: "btxn_sibling", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
					Classification: types.MatchClassificationExactMatch, ClassifiedAt: &past,
					Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_acme"), staleInvoiceSuggestion("inv_a", 100)},
					Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
				}}))
				_, err := s.svc.Confirm(ctx, firstLine.ID, "cust_acme", []bankline.Line{{InvoiceID: "inv_a", Amount: decimal.NewFromInt(100)}})
				s.Require().NoError(err)
				return "btxn_sibling"
			},
			wantClassification: types.MatchClassificationExactMatch,
			wantInvoiceIDs:     []string{"inv_b"},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			lineID := tt.setup(ctx)

			_, err := s.svc.Rematch(ctx)
			s.Require().NoError(err)

			got, err := s.GetStores().BankTransactionRepo.Get(ctx, lineID)
			s.Require().NoError(err)
			s.Equal(tt.wantClassification, got.Classification)
			invSug := invoiceSuggestionOf(got)
			s.Require().NotNil(invSug)
			gotIDs := make([]string, 0, len(invSug.Invoices))
			for _, c := range invSug.Invoices {
				gotIDs = append(gotIDs, c.InvoiceID)
			}
			s.Equal(tt.wantInvoiceIDs, gotIDs)
		})
	}
}

func (s *BankTransactionServiceSuite) TestRematch_NoOpWriteSuppression() {
	ctx := s.GetContext()
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cust_noop", Name: "NoopCo", ExternalID: "noop", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	invA := &invoice.Invoice{
		ID: "inv_noop_a", InvoiceNumber: lo.ToPtr("INV-NOOP-A"), CustomerID: "cust_noop", Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, invA))
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_noop", IdempotencyKey: "btxn_noop", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
		Classification: types.MatchClassificationNoMatchingInvoice, ClassifiedAt: &past,
		Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_noop")},
		Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
	}}))

	spyRepo := &spyingBankTransactionRepo{Repository: s.GetStores().BankTransactionRepo}
	params := s.serviceParams()
	params.BankTransactionRepo = spyRepo
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())

	// First pass updates the stale line.
	moreWork, err := svc.Rematch(ctx)
	s.Require().NoError(err)
	s.False(moreWork)
	s.Equal(1, spyRepo.updateCalls)

	afterFirst, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_noop")
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationExactMatch, afterFirst.Classification)
	firstClassifiedAt := *afterFirst.ClassifiedAt

	// Second pass with no invoice change must write nothing and preserve ClassifiedAt.
	moreWork, err = svc.Rematch(ctx)
	s.Require().NoError(err)
	s.False(moreWork)
	s.Equal(1, spyRepo.updateCalls, "unchanged line must skip DB Update")

	afterSecond, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_noop")
	s.Require().NoError(err)
	s.True(firstClassifiedAt.Equal(*afterSecond.ClassifiedAt), "ClassifiedAt must not change on no-op")
}

func (s *BankTransactionServiceSuite) TestRematch_SkipsIneligibleLines() {
	ctx := s.GetContext()
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cust_skip", Name: "SkipCo", ExternalID: "skip", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID: "inv_skip", InvoiceNumber: lo.ToPtr("INV-SKIP"), CustomerID: "cust_skip", Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
	}))

	tests := []struct {
		id             string
		status         types.BankTransactionStatus
		classification types.MatchClassification
		classifiedAt   *time.Time
		suggestions    []*suggestion.Suggestion
	}{
		{id: "btxn_unclassified", status: types.BankTransactionStatusPending, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_failed", status: types.BankTransactionStatusPending, classification: types.MatchClassificationSuggestionFailed, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_not_cust", status: types.BankTransactionStatusPending, classification: types.MatchClassificationNotCustomerPayment, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_unknown", status: types.BankTransactionStatusPending, classification: types.MatchClassificationUnknownCustomer, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_unclear", status: types.BankTransactionStatusPending, classification: types.MatchClassificationCustomerUnclear, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_no_cust_sug", status: types.BankTransactionStatusPending, classification: types.MatchClassificationNoMatchingInvoice, classifiedAt: &past},
		{id: "btxn_confirmed", status: types.BankTransactionStatusConfirmed, classification: types.MatchClassificationExactMatch, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
		{id: "btxn_ignored", status: types.BankTransactionStatusIgnored, classification: types.MatchClassificationNoMatchingInvoice, classifiedAt: &past, suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_skip")}},
	}

	batch := make([]*bankline.BankTransaction, 0, len(tests))
	for _, tt := range tests {
		batch = append(batch, &bankline.BankTransaction{
			ID: tt.id, IdempotencyKey: tt.id, FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
			Classification: tt.classification, ClassifiedAt: tt.classifiedAt, Suggestions: tt.suggestions,
			Source: types.BankTransactionSourceStatementUpload, ReconciliationStatus: tt.status, BaseModel: base,
		})
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, batch))

	spyRepo := &spyingBankTransactionRepo{Repository: s.GetStores().BankTransactionRepo}
	params := s.serviceParams()
	params.BankTransactionRepo = spyRepo
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())

	moreWork, err := svc.Rematch(ctx)
	s.Require().NoError(err)
	s.False(moreWork)
	s.Zero(spyRepo.updateCalls)

	for _, tt := range tests {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, tt.id)
		s.Require().NoError(err)
		s.Equal(tt.classification, got.Classification, tt.id)
		if tt.classifiedAt == nil {
			s.Nil(got.ClassifiedAt, tt.id)
		} else {
			s.True(tt.classifiedAt.Equal(*got.ClassifiedAt), tt.id)
		}
	}
}

func (s *BankTransactionServiceSuite) TestRematch_BulkScaleChunksAndLoadsInvoicesOncePerCustomer() {
	ctx := s.GetContext()
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	customerCounts := map[string]int{"cust_1": 150, "cust_2": 75, "cust_3": 25}
	for _, cid := range []string{"cust_1", "cust_2", "cust_3", "cust_idle"} {
		s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
			ID: cid, Name: cid, ExternalID: cid, TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
		}))
		s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
			ID: "inv_" + cid, InvoiceNumber: lo.ToPtr("INV-" + cid), CustomerID: cid, Currency: "usd",
			InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
			AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
		}))
	}

	var lines []*bankline.BankTransaction
	for _, cid := range []string{"cust_1", "cust_2", "cust_3"} {
		for i := 0; i < customerCounts[cid]; i++ {
			id := fmt.Sprintf("btxn_%s_%03d", cid, i)
			lines = append(lines, &bankline.BankTransaction{
				ID: id, IdempotencyKey: id, FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
				Classification: types.MatchClassificationNoMatchingInvoice, ClassifiedAt: &past,
				Suggestions: []*suggestion.Suggestion{customerSuggestionFor(cid)},
				Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
			})
		}
	}
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, lines))

	invSpy := &spyingInvoiceRepo{Repository: s.GetStores().InvoiceRepo}
	sugSpy := &spyingInvoiceSuggester{SuggestionService: invoicesuggestion.NewInvoiceSuggestionService()}
	params := s.serviceParams()
	params.InvoiceRepo = invSpy
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, sugSpy)

	moreWork, err := svc.Rematch(ctx)
	s.Require().NoError(err)
	s.False(moreWork)
	s.Equal(map[string]int{"cust_1": 1, "cust_2": 1, "cust_3": 1}, invSpy.listByCustomer, "open invoices loaded once per customer with lines, 0 for idle")
	s.Equal([]int{100, 50, 75, 25}, sugSpy.batchSizes, "chunked by classifyBatchSize=100 in sorted customer order")

	for _, l := range lines {
		got, err := s.GetStores().BankTransactionRepo.Get(ctx, l.ID)
		s.Require().NoError(err)
		s.Equal(types.MatchClassificationExactMatch, got.Classification, l.ID)
	}
}

func (s *BankTransactionServiceSuite) TestRematch_CarriesOnPastFailedCustomer() {
	ctx := s.GetContext()
	s.seed(100)
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{
		{
			ID: "btxn_acme", IdempotencyKey: "btxn_acme", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
			Classification: types.MatchClassificationExactMatch, ClassifiedAt: &past,
			Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_acme"), staleInvoiceSuggestion("inv_gone", 100)},
			Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
		},
		{
			ID: "btxn_other", IdempotencyKey: "btxn_other", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
			Classification: types.MatchClassificationExactMatch, ClassifiedAt: &past,
			Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_other"), staleInvoiceSuggestion("inv_gone", 100)},
			Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
		},
	}))

	params := s.serviceParams()
	params.InvoiceRepo = &spyingInvoiceRepo{Repository: s.GetStores().InvoiceRepo, failCustomerID: "cust_acme"}
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())

	_, err := svc.Rematch(ctx)
	s.Require().Error(err, "the failure is returned so the activity retries")

	got, err := s.GetStores().BankTransactionRepo.Get(ctx, "btxn_other")
	s.Require().NoError(err)
	invSug := invoiceSuggestionOf(got)
	s.Require().NotNil(invSug)
	s.Equal([]string{"inv_other"}, lo.Map(invSug.Invoices, func(c *suggestion.InvoiceCandidate, _ int) string { return c.InvoiceID }))
}

func (s *BankTransactionServiceSuite) TestRematch_MidRunInvoiceChangeSetsMoreWork() {
	ctx := s.GetContext()
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cust_race", Name: "RaceCo", ExternalID: "race", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	inv := &invoice.Invoice{
		ID: "inv_race", InvoiceNumber: lo.ToPtr("INV-RACE"), CustomerID: "cust_race", Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_race", IdempotencyKey: "btxn_race", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
		Classification: types.MatchClassificationNoMatchingInvoice, ClassifiedAt: &past,
		Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_race")},
		Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
	}}))

	invSpy := &spyingInvoiceRepo{
		Repository: s.GetStores().InvoiceRepo,
		onCustomerListed: func(hookCtx context.Context, _ string) {
			fresh := *inv
			fresh.UpdatedAt = clock.Now().Add(time.Second)
			s.Require().NoError(s.GetStores().InvoiceRepo.Update(hookCtx, &fresh))
		},
	}
	params := s.serviceParams()
	params.InvoiceRepo = invSpy
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())

	moreWork, err := svc.Rematch(ctx)
	s.Require().NoError(err)
	s.True(moreWork, "an invoice updated during rematch triggers a follow-up pass")
}

func (s *BankTransactionServiceSuite) TestRematch_ReChecksEligibilityUnderLock() {
	ctx := s.GetContext()
	past := clock.Now().Add(-time.Hour)
	base := types.GetDefaultBaseModel(ctx)
	base.CreatedAt, base.UpdatedAt = past, past

	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cust_lock", Name: "LockCo", ExternalID: "lock", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID: "inv_lock", InvoiceNumber: lo.ToPtr("INV-LOCK"), CustomerID: "cust_lock", Currency: "usd",
		InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100), BaseModel: base,
	}))
	s.Require().NoError(s.GetStores().BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_lock", IdempotencyKey: "btxn_lock", FileSHA256: "sha", Amount: decimal.NewFromInt(100), Currency: "usd",
		Classification: types.MatchClassificationNoMatchingInvoice, ClassifiedAt: &past,
		Suggestions: []*suggestion.Suggestion{customerSuggestionFor("cust_lock")},
		Source:      types.BankTransactionSourceStatementUpload, ReconciliationStatus: types.BankTransactionStatusPending, BaseModel: base,
	}}))

	spyRepo := &spyingBankTransactionRepo{
		Repository: s.GetStores().BankTransactionRepo,
		beforeForUpdate: func(hookCtx context.Context, id string) {
			cur, err := s.GetStores().BankTransactionRepo.Get(hookCtx, id)
			s.Require().NoError(err)
			s.Require().NoError(s.GetStores().BankTransactionRepo.Update(hookCtx,
				bankline.NewBuilder(cur).Ignore("concurrent ignore", clock.Now()).Build()))
		},
	}
	params := s.serviceParams()
	params.BankTransactionRepo = spyRepo
	customers := customersuggestion.NewCustomerSuggestionService(nil, service.NewCustomerService(params), params.AliasRepo, s.GetConfig(), s.GetLogger())
	svc := NewBankTransactionService(params, customers, invoicesuggestion.NewInvoiceSuggestionService())

	_, err := svc.Rematch(ctx)
	s.Require().NoError(err)
	s.Zero(spyRepo.updateCalls, "concurrently ignored line must not be overwritten under lock")
}
