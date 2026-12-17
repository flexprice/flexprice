package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type CreditNoteService interface {
	CreateCreditNote(ctx context.Context, req *dto.CreateCreditNoteRequest) (*dto.CreditNoteResponse, error)

	// PreviewCreditNote quotes what a credit note would come to, tax included, without writing
	// anything. Safe to call on every change the tenant makes.
	PreviewCreditNote(ctx context.Context, req *dto.CreateCreditNoteRequest) (*dto.CreditNotePreviewResponse, error)
	GetCreditNote(ctx context.Context, id string) (*dto.CreditNoteResponse, error)
	ListCreditNotes(ctx context.Context, filter *types.CreditNoteFilter) (*dto.ListCreditNotesResponse, error)

	// This method is used to void a credit note
	// this can be done when credit note is a adjustment and not a refund so we can cancel the adjustment
	VoidCreditNote(ctx context.Context, id string) error

	// This method is used to finalize a credit note
	// this can be done when credit note is a adjustment and not a refund so we can cancel the adjustment
	FinalizeCreditNote(ctx context.Context, id string, refundTarget *types.RefundTarget) error
}

type creditNoteService struct {
	ServiceParams
}

const (
	// CreditNoteNumberPrefix is the prefix for credit note numbers
	CreditNoteNumberPrefix = "CN"
	// CreditNoteNumberLength is the length of the random part of credit note number
	CreditNoteNumberLength = 8
)

func NewCreditNoteService(params ServiceParams) CreditNoteService {
	return &creditNoteService{
		ServiceParams: params,
	}
}

func (s *creditNoteService) CreateCreditNote(ctx context.Context, req *dto.CreateCreditNoteRequest) (*dto.CreditNoteResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var creditNote *creditnote.CreditNote
	isNewCreditNote := false
	taxService := NewTaxService(s.ServiceParams)

	// Start transaction
	err := s.DB.WithTx(ctx, func(tx context.Context) error {
		s.Logger.Info(ctx, "creating credit note",
			"invoice_id", req.InvoiceID,
			"reason", req.Reason,
			"line_items_count", len(req.LineItems))

		// Lock the invoice row FIRST — before any validation that reads
		// RefundedAmount. ValidateCreditNoteCreation -> validateCreditNoteAmounts
		// -> calculateMaxCreditableAmount computes AmountPaid - RefundedAmount,
		// a read-then-write on a mutable field. With the lock taken after that
		// check, two concurrent CreateCreditNote calls would both evaluate the
		// guard against unlocked state, both pass, and both produce valid credit
		// notes — an over-refund with no finalize-time race
		// (VAPT SFX-2026-0203-F02-EXT). Finalize and void already take this
		// lock; creation must too.
		if _, err := s.InvoiceRepo.GetForUpdate(tx, req.InvoiceID); err != nil {
			return err
		}

		// Get invoice with line items
		inv, err := s.InvoiceRepo.Get(tx, req.InvoiceID)
		if err != nil {
			return err
		}

		// A retry gets back the credit note it already created. This runs before validation,
		// which would otherwise count that credit note against its own line credit.
		if existingCreditNote := s.findRetriedCreditNote(tx, req, inv); existingCreditNote != nil {
			s.Logger.Info(ctx, "returning existing credit note for idempotency key",
				"idempotency_key", existingCreditNote.IdempotencyKey,
				"existing_credit_note_id", existingCreditNote.ID)
			creditNote = existingCreditNote
			return nil
		}

		// Validate credit note creation rules (reads the now-locked invoice)
		if err := s.ValidateCreditNoteCreation(tx, req); err != nil {
			return err
		}

		// Determine credit note type based on invoice payment status
		creditNoteType, err := s.getCreditNoteType(inv)
		if err != nil {
			return err
		}

		// Must run before number generation below - the number is random per
		// call and would break retry matching if hashed.
		if req.IdempotencyKey == nil {
			req.IdempotencyKey = lo.ToPtr(s.generateCreditNoteIdempotencyKey(req, creditNoteType))
		}

		// Generate credit note number if not provided
		if req.CreditNoteNumber == "" {
			req.CreditNoteNumber = types.GenerateShortIDWithPrefix(types.SHORT_ID_PREFIX_CREDIT_NOTE)
		}

		// The same steps the preview endpoint runs, held in memory.
		cn, taxResult, err := s.buildCreditNoteWithTax(tx, req, inv)
		if err != nil {
			return err
		}

		// Set correct credit note type and status
		cn.CreditNoteType = creditNoteType
		cn.CreditNoteStatus = types.CreditNoteStatusDraft
		cn.SubscriptionID = inv.SubscriptionID
		cn.CustomerID = inv.CustomerID

		// Create credit note with line items in a single transaction
		if err := s.CreditNoteRepo.CreateWithLineItems(tx, cn); err != nil {
			return err
		}

		// Persisting what the preview calculated is what makes a draft credit note carry the
		// breakdown behind its total, and finalize files against these rows rather than asking
		// the engine again.
		if err := taxService.PersistTaxResult(tx, types.TaxRateEntityTypeCreditNote, cn.ID, cn.Currency, taxResult); err != nil {
			return err
		}

		s.Logger.Info(ctx,
			"credit note created successfully",
			"credit_note_id", cn.ID,
			"credit_note_number", req.CreditNoteNumber,
			"invoice_id", req.InvoiceID,
			"total_amount", cn.TotalAmount,
		)

		// Convert to response
		creditNote = cn
		isNewCreditNote = true
		return nil
	})

	if err != nil {
		s.Logger.Error(ctx,
			"failed to create credit note",
			"error", err,
			"invoice_id", req.InvoiceID,
			"reason", req.Reason,
		)
		return nil, err
	}

	// Only a genuine insert is a "created" event - an idempotent cache hit
	// must not re-publish or re-finalize an already-processed credit note.
	if isNewCreditNote {
		s.publishSystemEvent(ctx, types.WebhookEventCreditNoteCreated, creditNote.ID)
	}

	if req.ProcessCreditNote && creditNote.CreditNoteStatus == types.CreditNoteStatusDraft {
		if err := s.FinalizeCreditNote(ctx, creditNote.ID, req.RefundTarget); err != nil {
			return nil, err
		}
	}

	// Get the updated credit note after processing
	updatedCreditNote, err := s.CreditNoteRepo.Get(ctx, creditNote.ID)
	if err != nil {
		return nil, err
	}

	return &dto.CreditNoteResponse{
		CreditNote: updatedCreditNote,
	}, nil
}

// PreviewCreditNote answers what the customer would get back, writing nothing. It runs the same
// validation and the same calculation the real thing does, so what is shown is what would be
// issued. Called only by the preview handler; CreateCreditNote runs the same steps itself and
// then persists them.
func (s *creditNoteService) PreviewCreditNote(ctx context.Context, req *dto.CreateCreditNoteRequest) (*dto.CreditNotePreviewResponse, error) {
	// A reason is required to issue a credit note but has no bearing on what it is taxed at,
	// and the dashboard quotes the figure while the tenant is still filling the form in. So
	// only what the quote actually depends on is checked here.
	if req.InvoiceID == "" {
		return nil, ierr.NewError("invoice_id is required").
			WithHint("Please provide the invoice to credit").
			Mark(ierr.ErrValidation)
	}
	if len(req.LineItems) == 0 {
		return nil, ierr.NewError("line_items is required").
			WithHint("Please provide at least one line item").
			Mark(ierr.ErrValidation)
	}
	for _, lineItem := range req.LineItems {
		if err := lineItem.Validate(); err != nil {
			return nil, err
		}
	}

	if err := s.ValidateCreditNoteCreation(ctx, req); err != nil {
		return nil, err
	}

	inv, err := s.InvoiceRepo.Get(ctx, req.InvoiceID)
	if err != nil {
		return nil, err
	}

	creditNoteType, err := s.getCreditNoteType(inv)
	if err != nil {
		return nil, err
	}

	cn, taxResult, err := s.buildCreditNoteWithTax(ctx, req, inv)
	if err != nil {
		return nil, err
	}

	preview := &dto.CreditNotePreviewResponse{
		Subtotal:       cn.TotalAmount.Sub(taxResult.TotalTaxAmount),
		TotalTax:       taxResult.TotalTaxAmount,
		TotalAmount:    cn.TotalAmount,
		Currency:       cn.Currency,
		CreditNoteType: creditNoteType,
		Taxes:          taxResult.TaxAppliedRecords,
	}

	return preview, nil
}

// buildCreditNoteWithTax builds the credit note a request would produce and asks the engine
// what it is taxed at, holding both in memory. Nothing is written, which is what lets
// PreviewCreditNote run it on every keystroke and lets CreateCreditNote run the identical step
// and then persist what came back.
//
// The total comes back gross. The money going back includes the tax the customer paid on it,
// total_amount is immutable, so the gross has to be settled before the row is written and the
// reversal undoes exactly this figure.
func (s *creditNoteService) buildCreditNoteWithTax(ctx context.Context, req *dto.CreateCreditNoteRequest, inv *invoice.Invoice) (*creditnote.CreditNote, *dto.TaxCalculationResult, error) {
	cn := req.ToCreditNote(ctx, inv)

	// A credit note returns what the customer paid, so its tax is decided by the tax the
	// invoice actually carries rather than by whatever engine the tenant uses now. An invoice
	// taxed natively, or taxed by an engine the tenant has since switched away from, would
	// otherwise be credited at today's engine's rates and refund tax that was never charged.
	provider, err := s.invoiceTaxProvider(ctx, inv.ID)
	if err != nil {
		return nil, nil, err
	}
	if !provider.IsExternal() {
		return cn, &dto.TaxCalculationResult{AmountTotal: cn.TotalAmount}, nil
	}

	engine, err := newTaxEngineForProvider(ctx, s.ServiceParams, provider)
	if err != nil {
		return nil, nil, err
	}

	taxResult, err := engine.Calculate(ctx, dto.TaxCalculationRequest{
		EntityType: types.TaxRateEntityTypeCreditNote,
		EntityID:   cn.ID,
		CustomerID: cn.CustomerID,
		Currency:   cn.Currency,
		Amount:     cn.TotalAmount,
		Reference:  creditNoteTaxReference(cn),
	})
	if err != nil {
		// No fallback to an untaxed credit note. Returning less than the customer paid is a
		// wrong document that looks right.
		s.Logger.Error(ctx, "tax engine could not price the credit note",
			"error", err,
			"credit_note_id", cn.ID,
			"invoice_id", cn.InvoiceID,
			"provider", engine.GetProvider())
		return nil, nil, err
	}

	cn.TotalAmount = taxResult.AmountTotal

	// A credit note's tax is only ever filed as a reversal of the invoice's, so its rows carry
	// that from the moment they are calculated.
	for _, record := range taxResult.TaxAppliedRecords {
		record.TaxApplied.TaxTransactionType = types.TaxTransactionTypeReversal
	}

	return cn, taxResult, nil
}

// invoiceTaxProvider reports which engine produced the tax an invoice carries. Empty when the
// invoice was taxed natively or carries no tax, which is what says a credit note against it
// adds none of its own.
func (s *creditNoteService) invoiceTaxProvider(ctx context.Context, invoiceID string) (types.TaxProvider, error) {
	filter := types.NewNoLimitTaxAppliedFilter()
	filter.EntityType = types.TaxRateEntityTypeInvoice
	filter.EntityID = invoiceID

	rows, err := s.TaxAppliedRepo.List(ctx, filter)
	if err != nil {
		return "", err
	}

	// A reversal row records tax being undone rather than tax the invoice carries.
	row, found := lo.Find(rows, func(applied *taxapplied.TaxApplied) bool {
		return !applied.IsReversal() && applied.Provider.IsExternal()
	})
	if !found {
		return "", nil
	}

	return row.Provider, nil
}

// creditNoteTaxReference is what the engine files a credit note's reversal under. The credit
// note's idempotency key is used rather than its id: it is a hash of the request, so a retry
// after a failed write sends the identical reference and the provider refuses the duplicate
// instead of reversing twice. It also contains no cn_, which the provider reserves.
func creditNoteTaxReference(cn *creditnote.CreditNote) string {
	if key := lo.FromPtr(cn.IdempotencyKey); key != "" {
		return key
	}
	return strings.TrimPrefix(cn.ID, types.UUID_PREFIX_CREDIT_NOTE+"_")
}

// findRetriedCreditNote returns the credit note an earlier call with the same idempotency key
// created, or nil. Without a key in the request it uses the key creation would generate; an
// invoice whose payment status has no credit note type cannot have one.
func (s *creditNoteService) findRetriedCreditNote(ctx context.Context, req *dto.CreateCreditNoteRequest, inv *invoice.Invoice) *creditnote.CreditNote {
	idempotencyKey := ""
	if req.IdempotencyKey != nil {
		idempotencyKey = *req.IdempotencyKey
	} else {
		creditNoteType, err := s.getCreditNoteType(inv)
		if err != nil {
			return nil
		}
		idempotencyKey = s.generateCreditNoteIdempotencyKey(req, creditNoteType)
	}

	existingCreditNote, err := s.CreditNoteRepo.GetByIdempotencyKey(ctx, idempotencyKey)
	if err != nil {
		return nil
	}
	return existingCreditNote
}

// generateCreditNoteIdempotencyKey hashes stable request content only;
// credit_note_number is excluded since it's random per call.
func (s *creditNoteService) generateCreditNoteIdempotencyKey(req *dto.CreateCreditNoteRequest, creditNoteType types.CreditNoteType) string {
	lineItems := make([]string, len(req.LineItems))
	for i, li := range req.LineItems {
		lineItems[i] = fmt.Sprintf("%s:%s", li.InvoiceLineItemID, li.Amount.String())
	}
	sort.Strings(lineItems)

	generator := idempotency.NewGenerator()
	return generator.GenerateKey(idempotency.ScopeCreditNote, map[string]any{
		"invoice_id":          req.InvoiceID,
		"reason":              req.Reason,
		"credit_note_type":    creditNoteType,
		"line_items":          strings.Join(lineItems, "|"),
		"process_credit_note": req.ProcessCreditNote,
	})
}

func (s *creditNoteService) GetCreditNote(ctx context.Context, id string) (*dto.CreditNoteResponse, error) {
	cn, err := s.CreditNoteRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	invoiceService := NewInvoiceService(s.ServiceParams)
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	customerService := NewCustomerService(s.ServiceParams)

	invoiceResponse, err := invoiceService.GetInvoice(ctx, cn.InvoiceID)
	if err != nil {
		return nil, err
	}

	var subscription *dto.SubscriptionResponse
	if cn.SubscriptionID != nil && lo.FromPtr(cn.SubscriptionID) != "" {
		sub, err := subscriptionService.GetSubscription(ctx, *cn.SubscriptionID)
		if err != nil {
			return nil, err
		}
		subscription = sub
	}

	var customerResp *dto.CustomerResponse
	if cn.CustomerID != "" {
		customerResp, err = customerService.GetCustomer(ctx, cn.CustomerID)
		if err != nil {
			return nil, err
		}
	}

	var customerData *customer.Customer
	if customerResp != nil {
		customerData = customerResp.Customer
	}

	return &dto.CreditNoteResponse{
		CreditNote:   cn,
		Invoice:      invoiceResponse,
		Subscription: subscription,
		Customer:     customerData,
	}, nil
}

func (s *creditNoteService) ListCreditNotes(ctx context.Context, filter *types.CreditNoteFilter) (*dto.ListCreditNotesResponse, error) {

	if err := filter.GetExpand().Validate(types.CreditNoteExpandConfig); err != nil {
		return nil, err
	}

	creditNotes, err := s.CreditNoteRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.CreditNoteRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Build response
	response := &dto.ListCreditNotesResponse{
		Items: make([]*dto.CreditNoteResponse, len(creditNotes)),
	}

	// Initialize service instances for expansion
	invoiceService := NewInvoiceService(s.ServiceParams)
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	customerService := NewCustomerService(s.ServiceParams)

	// If invoices are requested to be expanded, fetch all invoices in one query
	var invoicesByID map[string]*dto.InvoiceResponse
	if filter.GetExpand().Has(types.ExpandInvoice) && len(creditNotes) > 0 {
		// Extract unique invoice IDs
		invoiceIDs := make([]string, 0)
		invoiceIDMap := make(map[string]bool)
		for _, cn := range creditNotes {
			if cn.InvoiceID != "" && !invoiceIDMap[cn.InvoiceID] {
				invoiceIDs = append(invoiceIDs, cn.InvoiceID)
				invoiceIDMap[cn.InvoiceID] = true
			}
		}

		if len(invoiceIDs) > 0 {
			// Fetch all invoices in one query using filter with IDs
			invoiceFilter := &types.InvoiceFilter{
				InvoiceIDs: invoiceIDs,
			}
			invoicesResponse, err := invoiceService.ListInvoices(ctx, invoiceFilter)
			if err != nil {
				return nil, err
			}

			// Create a map for quick invoice lookup
			invoicesByID = make(map[string]*dto.InvoiceResponse, len(invoicesResponse.Items))
			for _, inv := range invoicesResponse.Items {
				invoicesByID[inv.ID] = inv
			}

			s.Logger.Debug(ctx, "fetched invoices for credit notes", "count", len(invoicesResponse.Items))
		}
	}

	// If subscriptions are requested to be expanded, fetch all subscriptions in one query
	var subscriptionsByID map[string]*dto.SubscriptionResponse
	if filter.GetExpand().Has(types.ExpandSubscription) && len(creditNotes) > 0 {
		// Extract unique subscription IDs
		subscriptionIDs := make([]string, 0)
		subscriptionIDMap := make(map[string]bool)
		for _, cn := range creditNotes {
			if cn.SubscriptionID != nil && *cn.SubscriptionID != "" && !subscriptionIDMap[*cn.SubscriptionID] {
				subscriptionIDs = append(subscriptionIDs, *cn.SubscriptionID)
				subscriptionIDMap[*cn.SubscriptionID] = true
			}
		}

		if len(subscriptionIDs) > 0 {
			// Fetch all subscriptions in one query using filter with IDs
			subscriptionFilter := &types.SubscriptionFilter{
				SubscriptionIDs: subscriptionIDs,
			}
			subscriptionsResponse, err := subscriptionService.ListSubscriptions(ctx, subscriptionFilter)
			if err != nil {
				return nil, err
			}

			// Create a map for quick subscription lookup
			subscriptionsByID = make(map[string]*dto.SubscriptionResponse, len(subscriptionsResponse.Items))
			for _, sub := range subscriptionsResponse.Items {
				subscriptionsByID[sub.ID] = sub
			}

			s.Logger.Debug(ctx, "fetched subscriptions for credit notes", "count", len(subscriptionsResponse.Items))
		}
	}

	// If customers are requested to be expanded, fetch all customers in one query
	var customersByID map[string]*dto.CustomerResponse
	if filter.GetExpand().Has(types.ExpandCustomer) && len(creditNotes) > 0 {
		// Extract unique customer IDs
		customerIDs := make([]string, 0)
		customerIDMap := make(map[string]bool)
		for _, cn := range creditNotes {
			if cn.CustomerID != "" && !customerIDMap[cn.CustomerID] {
				customerIDs = append(customerIDs, cn.CustomerID)
				customerIDMap[cn.CustomerID] = true
			}
		}

		if len(customerIDs) > 0 {
			// Fetch all customers in one query using filter with IDs
			customerFilter := &types.CustomerFilter{
				CustomerIDs: customerIDs,
			}
			customersResponse, err := customerService.GetCustomers(ctx, customerFilter)
			if err != nil {
				return nil, err
			}

			// Create a map for quick customer lookup
			customersByID = make(map[string]*dto.CustomerResponse, len(customersResponse.Items))
			for _, cust := range customersResponse.Items {
				customersByID[cust.ID] = cust
			}

			s.Logger.Debug(ctx, "fetched customers for credit notes", "count", len(customersResponse.Items))
		}
	}

	// Build response with expanded fields
	for i, cn := range creditNotes {
		response.Items[i] = &dto.CreditNoteResponse{
			CreditNote: cn,
		}

		// Add invoice if requested and available
		if filter.GetExpand().Has(types.ExpandInvoice) && cn.InvoiceID != "" {
			if inv, ok := invoicesByID[cn.InvoiceID]; ok {
				response.Items[i].Invoice = inv
			}
		}

		// Add subscription if requested and available
		if filter.GetExpand().Has(types.ExpandSubscription) && cn.SubscriptionID != nil && *cn.SubscriptionID != "" {
			if sub, ok := subscriptionsByID[*cn.SubscriptionID]; ok {
				response.Items[i].Subscription = sub
			}
		}

		// Add customer if requested and available
		if filter.GetExpand().Has(types.ExpandCustomer) && cn.CustomerID != "" {
			if cust, ok := customersByID[cn.CustomerID]; ok {
				response.Items[i].Customer = cust.Customer
			}
		}
	}

	response.Pagination = types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset())

	return response, nil
}

func (s *creditNoteService) VoidCreditNote(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("missing credit note ID").
			WithHint("Please provide a valid credit note ID to void.").
			Mark(ierr.ErrValidation)
	}

	cn, err := s.CreditNoteRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	// Only draft and finalized credit notes can be voided
	if cn.CreditNoteStatus != types.CreditNoteStatusDraft && cn.CreditNoteStatus != types.CreditNoteStatusFinalized {
		return ierr.NewError("cannot void this credit note").
			WithHintf("This credit note is %s and cannot be voided. You can only void draft or finalized credit notes.", cn.CreditNoteStatus).
			WithReportableDetails(map[string]any{
				"current_status": cn.CreditNoteStatus,
				"allowed_statuses": []types.CreditNoteStatus{
					types.CreditNoteStatusDraft,
					types.CreditNoteStatusFinalized,
				},
			}).
			Mark(ierr.ErrValidation)
	}

	// Check if this is a refund type credit note that has already been processed
	if cn.CreditNoteType == types.CreditNoteTypeRefund && cn.CreditNoteStatus == types.CreditNoteStatusFinalized {
		return ierr.NewError("cannot void completed refund").
			WithHint("This refund has already been processed and money has been added to the customer's wallet. Refunds cannot be voided once completed.").
			WithReportableDetails(map[string]any{
				"credit_note_status": cn.CreditNoteStatus,
				"credit_note_type":   cn.CreditNoteType,
			}).
			Mark(ierr.ErrValidation)
	}

	var originalStatus types.CreditNoteStatus

	err = s.DB.WithTx(ctx, func(tx context.Context) error {
		tx = activity.WithAction(tx, id, activity.CreditNoteVoided)
		// Lock to serialize against a concurrent finalize/void on the same invoice.
		if _, err := s.InvoiceRepo.GetForUpdate(tx, cn.InvoiceID); err != nil {
			return err
		}

		// Re-fetch under the lock and re-run the guards: the checks above ran
		// before the transaction, so a concurrent finalize may have committed
		// while this call waited on the invoice lock. Voiding the stale draft
		// snapshot would overwrite the finalized status, bypass the
		// completed-refund rejection, and skip the recalculation below (because
		// originalStatus would still read Draft).
		cn, err = s.CreditNoteRepo.Get(tx, cn.ID)
		if err != nil {
			return err
		}

		if cn.CreditNoteStatus != types.CreditNoteStatusDraft && cn.CreditNoteStatus != types.CreditNoteStatusFinalized {
			return ierr.NewError("cannot void this credit note").
				WithHintf("This credit note is %s and cannot be voided. You can only void draft or finalized credit notes.", cn.CreditNoteStatus).
				WithReportableDetails(map[string]any{
					"current_status": cn.CreditNoteStatus,
				}).
				Mark(ierr.ErrValidation)
		}

		if cn.CreditNoteType == types.CreditNoteTypeRefund && cn.CreditNoteStatus == types.CreditNoteStatusFinalized {
			return ierr.NewError("cannot void completed refund").
				WithHint("This refund has already been processed and money has been added to the customer's wallet. Refunds cannot be voided once completed.").
				WithReportableDetails(map[string]any{
					"credit_note_status": cn.CreditNoteStatus,
					"credit_note_type":   cn.CreditNoteType,
				}).
				Mark(ierr.ErrValidation)
		}

		// Tax already returned to the authority cannot be un-returned: the provider offers no
		// way to reverse a reversal, and filing a second correction would credit the tax twice.
		// Only a finalized credit note can carry one, because that is where it is filed. Read
		// on the locked record, because a concurrent finalize may have filed it since this
		// call read the credit note.
		if cn.CreditNoteStatus == types.CreditNoteStatusFinalized {
			taxFilter := types.NewNoLimitTaxAppliedFilter()
			taxFilter.EntityType = types.TaxRateEntityTypeCreditNote
			taxFilter.EntityID = cn.ID

			taxRows, err := s.TaxAppliedRepo.List(tx, taxFilter)
			if err != nil {
				return err
			}

			// A reversal row carrying a provider transaction is what says the reversal landed.
			reversed := lo.ContainsBy(taxRows, func(applied *taxapplied.TaxApplied) bool {
				return applied.IsReversal() && lo.FromPtr(applied.TaxTransactionID) != ""
			})
			if reversed {
				return ierr.NewError("cannot void a credit note whose tax was reversed").
					WithHint("The tax on this credit note has already been returned with the tax provider, and that cannot be undone. Issue a new invoice instead.").
					WithReportableDetails(map[string]any{
						"credit_note_id": cn.ID,
						"invoice_id":     cn.InvoiceID,
					}).
					Mark(ierr.ErrValidation)
			}
		}

		// Derived from the locked record, not the pre-transaction snapshot.
		originalStatus = cn.CreditNoteStatus

		cn.CreditNoteStatus = types.CreditNoteStatusVoided
		cn.VoidedAt = lo.ToPtr(clock.Now())
		if err := s.CreditNoteRepo.Update(tx, cn); err != nil {
			return err
		}

		if originalStatus == types.CreditNoteStatusFinalized {
			// Status must be persisted as Voided before this runs: RecalculateInvoiceAmounts
			// sums all Finalized credit notes, and would otherwise still count this one.
			invoiceService := NewInvoiceService(s.ServiceParams)
			if err := invoiceService.RecalculateInvoiceAmounts(tx, cn.InvoiceID); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		if ierr.IsValidation(err) {
			s.Logger.Info(ctx, "credit note void rejected", "error", err, "credit_note_id", cn.ID)
		} else {
			s.Logger.Error(ctx, "failed to void credit note",
				"error", err,
				"credit_note_id", cn.ID,
				"invoice_id", cn.InvoiceID)
		}
		return err
	}

	// Publish webhook event after successful transaction
	s.publishSystemEvent(ctx, types.WebhookEventCreditNoteUpdated, cn.ID)
	postCreditNoteJournal(ctx, s.ServiceParams, cn.ID)

	s.Logger.Info(ctx, "credit note voided successfully",
		"credit_note_id", id,
		"previous_status", originalStatus)

	return nil
}

func creditNoteAlreadyProcessedError(status types.CreditNoteStatus) error {
	return ierr.NewError("credit note already processed").
		WithHintf("This credit note is %s and cannot be processed again. Only draft credit notes can be finalized.", status).
		WithReportableDetails(map[string]any{
			"current_status":  status,
			"required_status": types.CreditNoteStatusDraft,
		}).
		Mark(ierr.ErrValidation)
}

func (s *creditNoteService) FinalizeCreditNote(ctx context.Context, id string, refundTarget *types.RefundTarget) error {
	if id == "" {
		return ierr.NewError("missing credit note ID").
			WithHint("Please provide a valid credit note ID to finalize.").
			Mark(ierr.ErrValidation)
	}

	cn, err := s.CreditNoteRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	if cn.CreditNoteStatus != types.CreditNoteStatusDraft {
		return creditNoteAlreadyProcessedError(cn.CreditNoteStatus)
	}

	// Additional validation before processing
	if cn.TotalAmount.IsZero() || cn.TotalAmount.IsNegative() {
		return ierr.NewError("credit note has no amount").
			WithHintf("This credit note has an amount of %s, but credit notes must have a positive amount to be processed.", cn.TotalAmount).
			WithReportableDetails(map[string]any{
				"total_amount": cn.TotalAmount,
			}).
			Mark(ierr.ErrValidation)
	}

	refundService := NewRefundService(s.ServiceParams)
	var plannedRefunds []*refund.Refund

	// Process the credit note in transaction
	err = s.DB.WithTx(ctx, func(tx context.Context) error {
		tx = activity.WithAction(tx, id, activity.CreditNoteFinalized)
		// Lock before any write so a concurrent finalize can't race the capacity check below.
		lockedInv, err := s.InvoiceRepo.GetForUpdate(tx, cn.InvoiceID)
		if err != nil {
			return err
		}

		// Re-fetch under the lock: a concurrent finalize of this exact credit note may have
		// already committed while this call was waiting on the invoice lock.
		cn, err = s.CreditNoteRepo.Get(tx, cn.ID)
		if err != nil {
			return err
		}
		if cn.CreditNoteStatus != types.CreditNoteStatusDraft {
			return creditNoteAlreadyProcessedError(cn.CreditNoteStatus)
		}

		// Re-check capacity under the lock: another credit note may have consumed it since draft
		// creation. Use cn's own type, not the invoice's current derived type, which may have
		// drifted (e.g. payment succeeded after this draft was created as an adjustment).
		maxCreditableAmount := s.calculateMaxCreditableAmount(tx, lockedInv, cn.CreditNoteType)
		if cn.TotalAmount.GreaterThan(maxCreditableAmount) {
			return ierr.NewError("credit amount exceeds available limit").
				WithHintf(
					"This credit note is for %s, but only %s is currently available to credit against this invoice. Another credit note may have been finalized against it since this one was created.",
					cn.TotalAmount, maxCreditableAmount,
				).
				WithReportableDetails(map[string]any{
					"credit_note_id":   cn.ID,
					"requested_amount": cn.TotalAmount,
					"maximum_allowed":  maxCreditableAmount,
					"invoice_id":       lockedInv.ID,
				}).
				Mark(ierr.ErrValidation)
		}

		if err := s.validateCreditNoteLineCredit(tx, cn); err != nil {
			return err
		}

		cn.CreditNoteStatus = types.CreditNoteStatusFinalized
		cn.FinalizedAt = lo.ToPtr(clock.Now())
		if err := s.CreditNoteRepo.Update(tx, cn); err != nil {
			return err
		}

		// Refund credit notes get a settlement ledger row per funding source. The rows are
		// planned here so they commit with the credit note; the money moves in Dispatch below,
		// after the transaction, because a gateway refund is external I/O.
		if cn.CreditNoteType == types.CreditNoteTypeRefund {
			plannedRefunds, err = refundService.PrepareRefundsForCreditNote(tx, cn, lockedInv, refundTarget)
			if err != nil {
				return err
			}
		}

		// Same tx as the refund rows above, so both commit/roll back together.
		if err := s.RecalculateInvoiceAmountsForCreditNote(tx, lockedInv, cn); err != nil {
			return err
		}

		// The money going back includes tax the tenant already filed, so that part of the
		// invoice's transaction is undone here, against the rows written when the credit note
		// was created. Inside this transaction and returning its error: a provider that refuses
		// rolls the whole finalize back rather than leaving a credit note issued with its tax
		// still filed.
		taxService := NewTaxService(s.ServiceParams)
		if err := taxService.ReverseTaxOnProvider(tx, dto.TaxReversalRequest{
			EntityType: types.TaxRateEntityTypeCreditNote,
			EntityID:   cn.ID,
			// The credit note carries the invoice it credits, and that invoice's rows carry
			// the transaction being undone.
			InvoiceID: cn.InvoiceID,
			Mode:      types.TaxReversalModePartial,
			Reference: creditNoteTaxReference(cn),
			// The gross figure going back, tax included. The engine splits it itself.
			Amount:   cn.TotalAmount,
			Currency: cn.Currency,
		}); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		if ierr.IsValidation(err) {
			s.Logger.Info(ctx, "credit note finalize rejected", "error", err, "credit_note_id", cn.ID)
		} else {
			s.Logger.Error(ctx, "failed to finalize credit note",
				"error", err,
				"credit_note_id", cn.ID,
				"invoice_id", cn.InvoiceID)
		}
		return err
	}

	// A dispatch failure leaves a PENDING row that RetryRefund can pick up; the credit note
	// itself is already finalized and must not be rolled back for it.
	for _, row := range plannedRefunds {
		if err := refundService.Dispatch(ctx, row.ID); err != nil {
			s.Logger.Error(ctx, "failed to dispatch refund for credit note",
				"error", err,
				"refund_id", row.ID,
				"credit_note_id", cn.ID,
				"invoice_id", cn.InvoiceID)
		}
	}

	// Publish webhook event after successful transaction
	s.publishSystemEvent(ctx, types.WebhookEventCreditNoteUpdated, cn.ID)
	postCreditNoteJournal(ctx, s.ServiceParams, cn.ID)

	s.Logger.Info(ctx, "credit note processed successfully",
		"credit_note_id", id,
		"total_amount", cn.TotalAmount)

	return nil
}

func (s *creditNoteService) ValidateCreditNoteCreation(ctx context.Context, req *dto.CreateCreditNoteRequest) error {
	// Validate invoice status and payment status
	inv, err := s.validateInvoiceEligibility(ctx, req.InvoiceID)
	if err != nil {
		return err
	}

	// Validate credit note amounts and line items
	if err := s.validateCreditNoteAmounts(ctx, req, inv); err != nil {
		return err
	}

	return nil
}

// validateInvoiceEligibility validates that the invoice is eligible for credit note creation
func (s *creditNoteService) validateInvoiceEligibility(ctx context.Context, invoiceID string) (*invoice.Invoice, error) {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	// Fetch line items separately (Get no longer eager-loads them)
	lineItems, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	inv.LineItems = lineItems

	// validate invoice status
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return nil, ierr.NewError("invoice not ready for credit note").
			WithHintf("You can only create credit notes for finalized invoices. This invoice is currently %s.", inv.InvoiceStatus).
			WithReportableDetails(map[string]any{
				"invoice_status": inv.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// validate invoice payment status
	if inv.PaymentStatus == types.PaymentStatusRefunded {
		return nil, ierr.NewError("cannot create credit note for fully refunded invoice").
			WithHintf("This invoice has already been fully refunded, so no additional credit notes can be created.").
			WithReportableDetails(map[string]any{
				"invoice_payment_status": inv.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	return inv, nil
}

// validateCreditNoteAmounts validates credit note amounts and line items
func (s *creditNoteService) validateCreditNoteAmounts(ctx context.Context, req *dto.CreateCreditNoteRequest, inv *invoice.Invoice) error {
	creditNoteType, err := s.getCreditNoteType(inv)
	if err != nil {
		return err
	}

	maxCreditableAmount := s.calculateMaxCreditableAmount(ctx, inv, creditNoteType)

	// Validate line items and calculate total amount
	totalCreditNoteAmount, err := s.validateLineItems(ctx, req, inv)
	if err != nil {
		return err
	}

	// Check if total amount exceeds max creditable amount
	if totalCreditNoteAmount.GreaterThan(maxCreditableAmount) {
		var messageTemplate string
		if creditNoteType == types.CreditNoteTypeRefund {
			messageTemplate = "You can only refund up to %s for this invoice. You're trying to refund %s, but only %s is available based on payments received."
		} else if creditNoteType == types.CreditNoteTypeAdjustment {
			messageTemplate = "You can only credit up to %s for this invoice. You're trying to credit %s, but only %s is available after accounting for payments and existing credits."
		}

		return ierr.NewError("credit amount exceeds available limit").
			WithHintf(
				messageTemplate,
				maxCreditableAmount, totalCreditNoteAmount, maxCreditableAmount,
			).
			WithReportableDetails(map[string]any{
				"requested_amount":    totalCreditNoteAmount,
				"maximum_allowed":     maxCreditableAmount,
				"credit_note_type":    creditNoteType,
				"invoice_total":       inv.Total,
				"invoice_amount_paid": inv.AmountPaid,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// calculateMaxCreditableAmount calculates the maximum amount creditable for the given type, using stored amounts
func (s *creditNoteService) calculateMaxCreditableAmount(ctx context.Context, inv *invoice.Invoice, creditNoteType types.CreditNoteType) decimal.Decimal {
	// Calculate max creditable amount based on credit note type using stored amounts
	var maxCreditableAmount decimal.Decimal
	if creditNoteType == types.CreditNoteTypeRefund {
		// For refunds: max = amount_paid - already_refunded
		// Example: Invoice total=$100, paid=$100, refunded=$30 → max refund=$70
		maxCreditableAmount = inv.AmountPaid.Sub(inv.RefundedAmount)
	} else if creditNoteType == types.CreditNoteTypeAdjustment {
		// For adjustments: max = total - already_adjusted - amount_paid
		// Example: Invoice total=$100, paid=$40, adjusted=$0 → max adjustment=$60
		// This prevents over-crediting: customer paid $40, max adjustment is $60,
		// resulting in effective invoice amount of $40 (which matches what was paid)
		maxCreditableAmount = inv.Total.Sub(inv.AdjustmentAmount).Sub(inv.AmountPaid)
	}

	// Ensure max creditable amount is not negative
	if maxCreditableAmount.LessThan(decimal.Zero) {
		maxCreditableAmount = decimal.Zero
	}

	s.Logger.Debug(ctx, "calculated max creditable amount using stored fields",
		"invoice_id", inv.ID,
		"credit_note_type", creditNoteType,
		"invoice_total", inv.Total,
		"invoice_amount_paid", inv.AmountPaid,
		"invoice_adjustment_amount", inv.AdjustmentAmount,
		"invoice_refunded_amount", inv.RefundedAmount,
		"max_creditable_amount", maxCreditableAmount)

	return maxCreditableAmount
}

// validateLineItems checks each requested line against the invoice line it credits and returns
// the request's total.
func (s *creditNoteService) validateLineItems(ctx context.Context, req *dto.CreateCreditNoteRequest, inv *invoice.Invoice) (decimal.Decimal, error) {
	requestedByLineID := make(map[string]decimal.Decimal)
	totalCreditNoteAmount := decimal.Zero
	for _, creditNoteLineItem := range req.LineItems {
		if err := addRequestedLineCredit(requestedByLineID, creditNoteLineItem.InvoiceLineItemID, creditNoteLineItem.Amount); err != nil {
			return decimal.Zero, err
		}
		totalCreditNoteAmount = totalCreditNoteAmount.Add(creditNoteLineItem.Amount)
	}

	if err := s.validateLineCredit(ctx, inv.ID, inv.LineItems, requestedByLineID); err != nil {
		return decimal.Zero, err
	}

	return totalCreditNoteAmount, nil
}

// validateCreditNoteLineCredit re-checks a draft's lines against the credit finalized on the
// invoice since the draft was created. Call it with the invoice row locked.
func (s *creditNoteService) validateCreditNoteLineCredit(ctx context.Context, cn *creditnote.CreditNote) error {
	creditNoteLineItems, err := s.storedCreditNoteLineItems(ctx, cn.ID)
	if err != nil {
		return err
	}

	requestedByLineID := make(map[string]decimal.Decimal)
	for _, creditNoteLineItem := range creditNoteLineItems {
		if err := addRequestedLineCredit(requestedByLineID, creditNoteLineItem.InvoiceLineItemID, creditNoteLineItem.Amount); err != nil {
			return err
		}
	}

	invoiceLineItems, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, cn.InvoiceID)
	if err != nil {
		return err
	}

	return s.validateLineCredit(ctx, cn.InvoiceID, invoiceLineItems, requestedByLineID)
}

// storedCreditNoteLineItems reads a credit note's line items from the database rather than
// from Get, which may serve a cached copy that is stale or was cached without its lines.
func (s *creditNoteService) storedCreditNoteLineItems(ctx context.Context, creditNoteID string) ([]*creditnote.CreditNoteLineItem, error) {
	filter := types.NewNoLimitCreditNoteFilter()
	filter.CreditNoteIDs = []string{creditNoteID}

	creditNotes, err := s.CreditNoteRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(creditNotes) == 0 {
		return nil, ierr.NewError("credit note not found").
			WithHintf("Credit note %s was not found.", creditNoteID).
			WithReportableDetails(map[string]any{
				"credit_note_id": creditNoteID,
			}).
			Mark(ierr.ErrNotFound)
	}

	return creditNotes[0].LineItems, nil
}

// addRequestedLineCredit adds one credit line to the per invoice line totals, rejecting
// amounts that are not positive.
func addRequestedLineCredit(requestedByLineID map[string]decimal.Decimal, invoiceLineItemID string, amount decimal.Decimal) error {
	if !amount.IsPositive() {
		return ierr.NewError("credit amount must be positive").
			WithHintf("Each credit note line item must credit a positive amount, but line item %s has %s.", invoiceLineItemID, amount).
			WithReportableDetails(map[string]any{
				"invoice_line_item_id":         invoiceLineItemID,
				"credit_note_line_item_amount": amount,
			}).
			Mark(ierr.ErrValidation)
	}

	requestedByLineID[invoiceLineItemID] = requestedByLineID[invoiceLineItemID].Add(amount)
	return nil
}

// validateLineCredit caps the credit on each invoice line, what finalized credit notes already
// gave back plus what is requested now, at what that line originally charged.
func (s *creditNoteService) validateLineCredit(
	ctx context.Context,
	invoiceID string,
	invoiceLineItems []*invoice.InvoiceLineItem,
	requestedByLineID map[string]decimal.Decimal,
) error {
	invoiceLineItemsByID := make(map[string]*invoice.InvoiceLineItem, len(invoiceLineItems))
	for _, lineItem := range invoiceLineItems {
		invoiceLineItemsByID[lineItem.ID] = lineItem
	}

	for invoiceLineItemID := range requestedByLineID {
		if _, ok := invoiceLineItemsByID[invoiceLineItemID]; !ok {
			return ierr.NewError("invalid line item selected").
				WithHintf("The line item you're trying to credit (%s) doesn't exist on this invoice.", invoiceLineItemID).
				Mark(ierr.ErrValidation)
		}
	}

	creditedByLineID, err := s.finalizedCreditByInvoiceLine(ctx, invoiceID)
	if err != nil {
		return err
	}

	for _, invLineItem := range invoiceLineItems {
		requested, ok := requestedByLineID[invLineItem.ID]
		if !ok {
			continue
		}

		alreadyCredited := creditedByLineID[invLineItem.ID]
		remaining := invLineItem.Amount.Sub(alreadyCredited)
		if requested.LessThanOrEqual(remaining) {
			continue
		}

		if remaining.IsNegative() {
			remaining = decimal.Zero
		}
		return ierr.NewError("credit amount too high for line item").
			WithHintf("You're trying to credit %s for this line item, but it was only charged %s on the original invoice and %s has already been credited, so at most %s remains.",
				requested, invLineItem.Amount, alreadyCredited, remaining).
			WithReportableDetails(map[string]any{
				"invoice_line_item_id":     invLineItem.ID,
				"invoice_line_item_amount": invLineItem.Amount,
				"requested_amount":         requested,
				"already_credited_amount":  alreadyCredited,
				"remaining_amount":         remaining,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// finalizedCreditByInvoiceLine sums the credit finalized credit notes have given back on each
// line of the invoice. Drafts give nothing back until finalized, which re-checks them; voided
// credit notes no longer count. Negative lines finalized before amounts had to be positive are
// skipped so they cannot raise a line's limit.
func (s *creditNoteService) finalizedCreditByInvoiceLine(ctx context.Context, invoiceID string) (map[string]decimal.Decimal, error) {
	filter := types.NewNoLimitCreditNoteFilter()
	filter.InvoiceID = invoiceID
	filter.CreditNoteStatus = []types.CreditNoteStatus{types.CreditNoteStatusFinalized}

	creditNotes, err := s.CreditNoteRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	creditedByLineID := make(map[string]decimal.Decimal)
	for _, cn := range creditNotes {
		for _, lineItem := range cn.LineItems {
			if !lineItem.Amount.IsPositive() {
				continue
			}
			creditedByLineID[lineItem.InvoiceLineItemID] = creditedByLineID[lineItem.InvoiceLineItemID].Add(lineItem.Amount)
		}
	}

	return creditedByLineID, nil
}

func (s *creditNoteService) getCreditNoteType(inv *invoice.Invoice) (types.CreditNoteType, error) {
	// Determine credit note type based on invoice payment status
	switch inv.PaymentStatus {
	case types.PaymentStatusSucceeded:
		// Full payment received - can issue refund
		return types.CreditNoteTypeRefund, nil
	case types.PaymentStatusPartiallyRefunded:
		// Partial refund already issued - can issue additional refund
		return types.CreditNoteTypeRefund, nil
	case types.PaymentStatusFailed:
		// Payment failed - adjustment to reduce invoice amount
		return types.CreditNoteTypeAdjustment, nil
	case types.PaymentStatusPending, types.PaymentStatusProcessing:
		// Payment not yet complete - adjustment is appropriate
		return types.CreditNoteTypeAdjustment, nil
	default:
		return "", ierr.NewError("unknown payment status").
			WithHintf("Unknown payment status - %s", inv.PaymentStatus).
			WithReportableDetails(map[string]any{
				"payment_status": inv.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}
}

func (c *creditNoteService) RecalculateInvoiceAmountsForCreditNote(ctx context.Context, inv *invoice.Invoice, cn *creditnote.CreditNote) error {
	// Validate invoice status
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		c.Logger.Info(ctx, "invoice is not finalized, skipping recalculation", "invoice_id", inv.ID)
		return nil
	}

	// Update amounts and payment status based on credit note type
	if cn.CreditNoteType == types.CreditNoteTypeRefund {
		ctx = activity.WithAction(ctx, inv.ID, activity.InvoiceRefunded)
		inv.RefundedAmount = inv.RefundedAmount.Add(cn.TotalAmount)

		// Update payment status based on refund amount
		if inv.RefundedAmount.Equal(inv.AmountPaid) {
			inv.PaymentStatus = types.PaymentStatusRefunded
		} else if inv.RefundedAmount.GreaterThan(decimal.Zero) {
			inv.PaymentStatus = types.PaymentStatusPartiallyRefunded
		}

	} else if cn.CreditNoteType == types.CreditNoteTypeAdjustment {
		inv.AdjustmentAmount = inv.AdjustmentAmount.Add(cn.TotalAmount)
		inv.AmountDue = inv.Total.Sub(inv.AdjustmentAmount)

		// Recalculate remaining amount (ensure it doesn't go negative)
		inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)

		// Update payment status if invoice is now fully satisfied
		if inv.AmountRemaining.Equal(decimal.Zero) {
			inv.PaymentStatus = types.PaymentStatusSucceeded
		}
	}

	if err := c.InvoiceRepo.Update(ctx, inv); err != nil {
		return err
	}

	// Log the changes made
	c.Logger.Info(ctx, "invoice amounts recalculated after credit note",
		"invoice_id", inv.ID,
		"credit_note_id", cn.ID,
	)

	return nil
}

func (c *creditNoteService) publishSystemEvent(ctx context.Context, eventType string, creditNoteID string) {
	webhookPayload, err := json.Marshal(webhookDto.InternalCreditNoteEvent{
		CreditNoteID: creditNoteID,
		TenantID:     types.GetTenantID(ctx),
	})
	if err != nil {
		c.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventType,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeCreditNote,
		EntityID:      creditNoteID,
	}
	c.Logger.Info(ctx, "attempting to publish webhook event",
		"webhook_id", webhookEvent.ID,
		"event_name", eventType,
		"credit_note_id", creditNoteID,
		"tenant_id", webhookEvent.TenantID,
		"environment_id", webhookEvent.EnvironmentID,
	)

	if err := c.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		c.Logger.Error(ctx, "failed to publish webhook event",
			"error", err,
			"webhook_id", webhookEvent.ID,
			"event_name", eventType,
			"credit_note_id", creditNoteID,
		)
		return
	}

	c.Logger.Info(ctx, "webhook event published successfully",
		"webhook_id", webhookEvent.ID,
		"event_name", eventType,
		"credit_note_id", creditNoteID,
	)

}
