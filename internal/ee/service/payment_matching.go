package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// PaymentMatchingService runs the transactions surface: bank statement lines staged in bank_transactions, matched to
// a customer and that customer's invoices, edited and confirmed by a person; and the payments no bank line wrote.
type PaymentMatchingService interface {
	// ListTransactions pages bank lines in any status and payments no bank line wrote, newest money first.
	ListTransactions(ctx context.Context, filter *types.TransactionFilter) (*dto.ListTransactionsResponse, error)
	GetBankTransaction(ctx context.Context, id string) (*dto.BankTransactionResponse, error)
	// UpdateBankTransaction sets the person's customer and split on a PENDING line.
	UpdateBankTransaction(ctx context.Context, id string, req dto.UpdateBankTransactionRequest) (*dto.BankTransactionResponse, error)
	// Confirm writes a PENDING line's money into payments, invoices and the wallet in one transaction.
	Confirm(ctx context.Context, id string, req dto.ConfirmBankTransactionRequest) (*dto.BankTransactionResponse, error)
	// ConfirmBatch confirms exact suggestions, each line in its own transaction.
	ConfirmBatch(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error)
	// Reopen undoes a confirmation (unless synced to an external provider), an ignore or a duplicate mark.
	Reopen(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error)
	Ignore(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error)
	MarkDuplicate(ctx context.Context, id string, req dto.MarkDuplicateRequest) (*dto.BankTransactionResponse, error)
	Classify(ctx context.Context, req dto.ClassifyBankTransactionsRequest) (*dto.ClassifyBankTransactionsResponse, error)
	InvoiceCandidates(ctx context.Context, invoiceID string) (*dto.InvoicePaymentCandidatesResponse, error)
	ListCustomerAliases(ctx context.Context, customerID string, filter *types.QueryFilter) (*dto.ListCustomerAliasesResponse, error)
	DeleteCustomerAlias(ctx context.Context, aliasID string) error
}

type paymentMatchingService struct {
	ServiceParams
	classifier *paymentClassifier
}

func NewPaymentMatchingService(params ServiceParams) PaymentMatchingService {
	return &paymentMatchingService{ServiceParams: params, classifier: &paymentClassifier{}}
}

const (
	// classifierPaidLookback bounds how far back settled invoices are read to spot a line for an invoice already paid.
	classifierPaidLookback = 180 * 24 * time.Hour
	// confirmBatchPageSize is how many exact suggestions one batch page reads.
	confirmBatchPageSize = 200
	// invoiceCandidatesMax caps the bank lines one invoice's payment candidates list.
	invoiceCandidatesMax = 50
	// classifyMaxLines caps the lines one classify request handles; more must be sent by id, a page at a time.
	classifyMaxLines = 1000
	// resolverNamesakeLookups bounds the customers a narrowed run checks for namesakes, and the namesakes read per name.
	resolverNamesakeLookups = 50
	// batch results
	batchConfirmed        = "confirmed"
	batchAlreadyConfirmed = "already_confirmed"
	batchSkipped          = "skipped"
	batchFailed           = "failed"
)

// nameSuffixes are legal-form words dropped before comparing a payer with a customer name.
var nameSuffixes = map[string]bool{
	"INC": true, "LLC": true, "LTD": true, "LIMITED": true, "PVT": true, "PRIVATE": true, "CORP": true,
	"CORPORATION": true, "CO": true, "PLC": true, "GMBH": true, "LLP": true, "SA": true, "AG": true, "BV": true,
}

// genericPayerWords never name a payer on their own, so a name made only of them is never learned.
var genericPayerWords = map[string]bool{
	"CASH": true, "DEPOSIT": true, "DEP": true, "TRANSFER": true, "TRF": true, "NEFT": true, "RTGS": true, "IMPS": true,
	"UPI": true, "ACH": true, "WIRE": true, "CHEQUE": true, "CHQ": true, "CHECK": true, "CREDIT": true, "CR": true,
	"PAYMENT": true, "PAYMENTS": true, "INWARD": true, "REMITTANCE": true, "SWIFT": true, "BANK": true, "INTEREST": true,
	"REFUND": true, "REVERSAL": true, "ONLINE": true, "MOBILE": true, "BRANCH": true, "ATM": true, "POS": true,
}

func (s *paymentMatchingService) ListTransactions(ctx context.Context, filter *types.TransactionFilter) (*dto.ListTransactionsResponse, error) {
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	filter.SplitClassifications()
	if !filter.View.Valid() {
		return nil, ierr.NewErrorf("unknown view %q", filter.View).
			WithHint("view is one of all, needs_review, unmatched, matched, excluded").
			Mark(ierr.ErrValidation)
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	filter.ProcessingFiles = s.PaymentReclassifier.processingFiles(ctx)

	page, err := s.TransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	items, err := s.transactionResponses(ctx, page.Items)
	if err != nil {
		return nil, err
	}
	resp := &dto.ListTransactionsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(page.Total, filter.GetLimit(), filter.GetOffset()),
	}
	if filter.Include == types.TransactionListIncludeSummary {
		summary, err := s.TransactionRepo.Summary(ctx, filter)
		if err != nil {
			return nil, err
		}
		resp.Summary = dto.NewTransactionSummaryResponse(summary)
	}
	return resp, nil
}

// transactionResponses loads the page's bank lines and payments and returns them in the page's order.
func (s *paymentMatchingService) transactionResponses(ctx context.Context, refs []paymentmatching.TransactionRef) ([]*dto.TransactionResponse, error) {
	items := make([]*dto.TransactionResponse, 0, len(refs))
	if len(refs) == 0 {
		return items, nil
	}
	var lineIDs, paymentIDs []string
	for _, ref := range refs {
		if ref.Kind == types.TransactionKindBankTransaction {
			lineIDs = append(lineIDs, ref.ID)
		} else {
			paymentIDs = append(paymentIDs, ref.ID)
		}
	}

	lineByID := map[string]*dto.BankTransactionResponse{}
	if len(lineIDs) > 0 {
		filter := types.NewNoLimitBankTransactionFilter()
		filter.IDs = lineIDs
		lines, err := s.BankTransactionRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		responses, err := s.bankResponses(ctx, lines)
		if err != nil {
			return nil, err
		}
		for _, r := range responses {
			lineByID[r.ID] = r
		}
	}

	paymentByID := map[string]*payment.Payment{}
	invoiceCustomers := map[string]string{}
	invoiceNumbers := map[string]*string{}
	if len(paymentIDs) > 0 {
		filter := types.NewNoLimitPaymentFilter()
		filter.PaymentIDs = paymentIDs
		payments, err := s.PaymentRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		paymentByID = lo.SliceToMap(payments, func(p *payment.Payment) (string, *payment.Payment) { return p.ID, p })
		invoiceFilter := types.NewNoLimitInvoiceFilter()
		invoiceFilter.InvoiceIDs = lo.Uniq(lo.Map(payments, func(p *payment.Payment, _ int) string { return p.DestinationID }))
		invoiceFilter.SkipLineItems = true
		invoices, err := s.InvoiceRepo.List(ctx, invoiceFilter)
		if err != nil {
			return nil, err
		}
		invoiceCustomers = lo.SliceToMap(invoices, func(inv *invoice.Invoice) (string, string) { return inv.ID, inv.CustomerID })
		invoiceNumbers = lo.SliceToMap(invoices, func(inv *invoice.Invoice) (string, *string) { return inv.ID, inv.InvoiceNumber })
	}
	names, err := s.customerNames(ctx, lo.Uniq(lo.Values(invoiceCustomers)))
	if err != nil {
		return nil, err
	}

	for _, ref := range refs {
		if line, ok := lineByID[ref.ID]; ok {
			customer := line.Customer
			if customer == nil && line.Match != nil {
				customer = line.Match.SuggestedCustomer
			}
			items = append(items, &dto.TransactionResponse{
				Kind: types.TransactionKindBankTransaction, ID: line.ID, Amount: line.Amount, Currency: line.Currency,
				ReceivedAt: line.ValueDate, Status: string(line.ReconciliationStatus), Customer: customer, BankTransaction: line,
				MatchedBy: lo.Ternary(line.ReconciliationStatus == types.BankTransactionStatusConfirmed, types.TransactionMatchedByUser, ""),
			})
			continue
		}
		p, ok := paymentByID[ref.ID]
		if !ok {
			continue
		}
		// As develop's payment list does, the payment names the invoice it paid.
		payment := dto.NewPaymentResponse(p)
		payment.InvoiceNumber = invoiceNumbers[p.DestinationID]
		items = append(items, &dto.TransactionResponse{
			Kind: types.TransactionKindPayment, ID: p.ID, Amount: p.Amount, Currency: p.Currency,
			ReceivedAt: lo.FromPtrOr(p.SucceededAt, p.CreatedAt), Status: string(p.PaymentStatus), MatchedBy: types.TransactionMatchedBySystem,
			Customer: s.customerRef(lo.EmptyableToPtr(invoiceCustomers[p.DestinationID]), names),
			Payment:  payment,
		})
	}
	return items, nil
}

func (s *paymentMatchingService) GetBankTransaction(ctx context.Context, id string) (*dto.BankTransactionResponse, error) {
	line, err := s.BankTransactionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.bankResponse(ctx, line)
}

func (s *paymentMatchingService) bankResponse(ctx context.Context, line *banktransaction.BankTransaction) (*dto.BankTransactionResponse, error) {
	responses, err := s.bankResponses(ctx, []*banktransaction.BankTransaction{line})
	if err != nil {
		return nil, err
	}
	return responses[0], nil
}

func (s *paymentMatchingService) UpdateBankTransaction(ctx context.Context, id string, req dto.UpdateBankTransactionRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "edited")
		}
		if req.CustomerID != nil {
			customerID := strings.TrimSpace(*req.CustomerID)
			if customerID != "" {
				if _, err := s.CustomerRepo.Get(txCtx, customerID); err != nil {
					return err
				}
			}
			line.CustomerID = lo.EmptyableToPtr(customerID)
		}
		if req.Split != nil {
			if _, err := s.checkSplit(txCtx, line, line.ChosenCustomerID(), req.Split); err != nil {
				return err
			}
			line.Split = req.Split
		}
		// A saved split made for the previous customer is cleared when it no longer fits the new one.
		if req.CustomerID != nil && req.Split == nil && line.Split != nil {
			_, err := s.checkSplit(txCtx, line, line.ChosenCustomerID(), line.Split)
			switch {
			case ierr.IsValidation(err) || ierr.IsNotFound(err) || ierr.IsVersionConflict(err):
				line.Split = nil
			case err != nil:
				return err
			}
		}
		line.UpdatedAt = clock.Now()
		return s.BankTransactionRepo.Update(txCtx, line)
	})
	if err != nil {
		return nil, err
	}
	return s.GetBankTransaction(ctx, id)
}

func (s *paymentMatchingService) Ignore(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "ignored")
		}
		line.ReconciliationStatus = types.BankTransactionStatusIgnored
		line.IgnoreReason = &req.Reason
		line.UpdatedAt = clock.Now()
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionIgnored), line)
	})
	if err != nil {
		return nil, err
	}
	return s.GetBankTransaction(ctx, id)
}

func (s *paymentMatchingService) MarkDuplicate(ctx context.Context, id string, req dto.MarkDuplicateRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.DuplicateOfID == id {
		return nil, ierr.NewError("a line cannot duplicate itself").WithHint("Name the earlier line this one repeats").Mark(ierr.ErrValidation)
	}
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := s.BankTransactionRepo.Get(txCtx, req.DuplicateOfID); err != nil {
			return err
		}
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "marked duplicate")
		}
		line.ReconciliationStatus = types.BankTransactionStatusDuplicate
		line.DuplicateOfID = &req.DuplicateOfID
		line.UpdatedAt = clock.Now()
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionMarkedDuplicate), line)
	})
	if err != nil {
		return nil, err
	}
	return s.GetBankTransaction(ctx, id)
}

// notPending is the 409 for an action only a PENDING line allows.
func (s *paymentMatchingService) notPending(line *banktransaction.BankTransaction, action string) error {
	return ierr.NewErrorf("bank transaction is %s", line.ReconciliationStatus).
		WithHintf("Only a pending line can be %s; reopen it first", action).
		WithReportableDetails(map[string]any{"bank_transaction_id": line.ID, "reconciliation_status": line.ReconciliationStatus}).
		Mark(ierr.ErrVersionConflict)
}

// checkSplit checks a split against the line and the customer: its shape, and that every invoice is the customer's,
// finalized, in the line's currency and owes at least its amount. A credit needs a customer. It returns the invoices
// by id.
func (s *paymentMatchingService) checkSplit(ctx context.Context, line *banktransaction.BankTransaction, customerID string, split *types.BankTransactionSplit) (map[string]*invoice.Invoice, error) {
	if err := split.Validate(line.Amount); err != nil {
		return nil, err
	}
	if customerID == "" && (len(split.Lines) > 0 || split.CreditAmount.IsPositive()) {
		return nil, ierr.NewError("choose the customer first").
			WithHint("A split to invoices or to credit needs the line's customer").
			Mark(ierr.ErrValidation)
	}
	invoices := map[string]*invoice.Invoice{}
	if len(split.Lines) == 0 {
		return invoices, nil
	}
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = lo.Map(split.Lines, func(l types.BankTransactionSplitLine, _ int) string { return l.InvoiceID })
	filter.SkipLineItems = true
	found, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	invoices = lo.SliceToMap(found, func(inv *invoice.Invoice) (string, *invoice.Invoice) { return inv.ID, inv })
	for _, l := range split.Lines {
		if err := s.checkSplitInvoice(invoices[l.InvoiceID], l, customerID, line.Currency); err != nil {
			return nil, err
		}
	}
	return invoices, nil
}

func (s *paymentMatchingService) checkSplitInvoice(inv *invoice.Invoice, l types.BankTransactionSplitLine, customerID, currency string) error {
	details := map[string]any{"invoice_id": l.InvoiceID}
	switch {
	case inv == nil:
		return ierr.NewErrorf("invoice %s not found", l.InvoiceID).WithHint("Choose an invoice of this customer").WithReportableDetails(details).Mark(ierr.ErrNotFound)
	case inv.CustomerID != customerID:
		return ierr.NewErrorf("invoice %s belongs to another customer", l.InvoiceID).WithHint("Choose an invoice of the line's customer").WithReportableDetails(details).Mark(ierr.ErrValidation)
	case inv.InvoiceStatus != types.InvoiceStatusFinalized:
		return ierr.NewErrorf("invoice %s is %s", l.InvoiceID, inv.InvoiceStatus).WithHint("Only a finalized invoice can be paid").WithReportableDetails(details).Mark(ierr.ErrValidation)
	case !types.IsMatchingCurrency(inv.Currency, currency):
		return ierr.NewErrorf("invoice %s is in %s, the line in %s", l.InvoiceID, inv.Currency, currency).WithHint("Choose an invoice in the line's currency").WithReportableDetails(details).Mark(ierr.ErrValidation)
	case l.Amount.GreaterThan(inv.AmountRemaining):
		return ierr.NewErrorf("invoice %s owes %s, less than %s", l.InvoiceID, inv.AmountRemaining, l.Amount).
			WithHint("Put no more on an invoice than it owes; keep the rest as credit or write it off").
			WithReportableDetails(details).
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

// classifyScope narrows a classification run: to listed lines, or to the lines of listed customers.
type classifyScope struct {
	lineIDs     []string
	customerIDs []string
	// useAI asks the AI about every line in scope before matching; only background runs set it.
	useAI bool
	// storeCustomerStage stores each line's customer stage as soon as it is known, for an import's progress.
	storeCustomerStage bool
	// maxLines, when set, refuses an unscoped run over more pending lines than this.
	maxLines int
	// displaced are lines whose suggested invoices a confirmation just paid, by line.
	displaced map[string]*types.DisplacedBy
}

func (s *paymentMatchingService) Classify(ctx context.Context, req dto.ClassifyBankTransactionsRequest) (*dto.ClassifyBankTransactionsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	resp, err := s.classify(ctx, classifyScope{lineIDs: req.IDs, maxLines: classifyMaxLines})
	if err != nil {
		return nil, err
	}
	// Lines the AI never read and the rules could not place are read in the background, never in the request.
	s.PaymentReclassifier.EnqueueLines(ctx, s.ServiceParams, resp.unresolved)
	return resp.ClassifyBankTransactionsResponse, nil
}

// classifyResult is a classification run's answer and the lines whose customer stayed unknown.
type classifyResult struct {
	*dto.ClassifyBankTransactionsResponse
	unresolved []string
}

// classify matches the PENDING lines and stores a suggestion for each line in scope: first whose money it is, then
// which of that customer's open invoices it pays. Every PENDING line is walked in value-date order, so one invoice is
// never proposed to two lines; a customer-scoped run reads only those customers' invoices. It writes only the
// suggestion fields. With useAI, the AI reads every line in scope first; without it, an answer stored earlier is reused.
func (s *paymentMatchingService) classify(ctx context.Context, scope classifyScope) (*classifyResult, error) {
	ctx = types.WithForceWriter(ctx)
	open, err := s.pendingLines(ctx)
	if err != nil {
		return nil, err
	}
	if scope.maxLines > 0 && len(scope.lineIDs) == 0 && len(scope.customerIDs) == 0 && len(open) > scope.maxLines {
		return nil, ierr.NewErrorf("%d pending lines is more than one request classifies", len(open)).
			WithHintf("Classify at most %d lines per request, passing their ids", scope.maxLines).
			WithReportableDetails(map[string]any{"pending_lines": len(open), "max_lines": scope.maxLines}).
			Mark(ierr.ErrValidation)
	}
	openInvoices, paidInvoices, err := s.classifierInvoices(ctx, scope.customerIDs)
	if err != nil {
		return nil, err
	}
	resolver, err := s.newCustomerResolver(ctx, open, append(openInvoices, paidInvoices...), len(scope.customerIDs) > 0)
	if err != nil {
		return nil, err
	}

	wantedLines := lo.SliceToMap(scope.lineIDs, func(id string) (string, bool) { return id, true })
	wantedCustomers := lo.SliceToMap(scope.customerIDs, func(id string) (string, bool) { return id, true })
	inScope := func(line *banktransaction.BankTransaction) bool { return len(wantedLines) == 0 || wantedLines[line.ID] }
	run := &classifyRun{
		open: openInvoices, paid: paidInvoices, lines: lo.SliceToMap(open, func(l *banktransaction.BankTransaction) (string, *banktransaction.BankTransaction) { return l.ID, l }),
		resolver: resolver, duplicates: s.duplicates(open), claimed: map[string]string{}, answers: map[string]aiAnswer{}, now: clock.Now(),
	}
	if scope.useAI {
		if err := s.identifyWithAI(ctx, run, lo.Filter(open, func(l *banktransaction.BankTransaction, _ int) bool { return inScope(l) }), scope.storeCustomerStage); err != nil {
			return nil, err
		}
	}

	resp := &classifyResult{ClassifyBankTransactionsResponse: &dto.ClassifyBankTransactionsResponse{Counts: map[types.MatchClassification]int{}, Version: paymentClassifierVersion}}
	for _, line := range open {
		answer := run.answer(line.ID)
		result := s.classifier.classify(s.classifierInput(run, line, answer))
		if len(wantedCustomers) > 0 && !wantedCustomers[result.customerID] {
			continue
		}
		s.claim(run.claimed, line, result)
		if !inScope(line) {
			continue
		}
		evidence := s.evidence(run, line, result, answer)
		if result, evidence.DisplacedBy = s.displacedResult(run, line, result, scope.displaced[line.ID]); evidence.DisplacedBy != nil {
			evidence.Reasons = result.reasons
		}
		if err := s.saveSuggestion(ctx, line, result, evidence, run.now); err != nil {
			return nil, err
		}
		resp.Classified++
		resp.Counts[result.classification]++
		if answer.evidence == nil && answer.status == "" && s.needsAI(result) {
			resp.unresolved = append(resp.unresolved, line.ID)
		}
	}
	return resp, nil
}

// classifyRun is what one classification run reads once and shares across its lines.
type classifyRun struct {
	open, paid []*invoice.Invoice
	lines      map[string]*banktransaction.BankTransaction
	resolver   *customerResolver
	duplicates map[string]string
	claimed    map[string]string
	// answers are the AI's answers asked for in this run, by line.
	answers map[string]aiAnswer
	mu      sync.Mutex
	now     time.Time
}

// aiAnswer is the AI's answer for one line and how the call went.
type aiAnswer struct {
	evidence *types.AIMatchEvidence
	status   types.AIStatus
}

// answer is the AI's answer for a line: asked in this run, else the one stored with its last suggestion.
func (r *classifyRun) answer(lineID string) aiAnswer {
	r.mu.Lock()
	answer, ok := r.answers[lineID]
	r.mu.Unlock()
	if ok {
		return answer
	}
	if line := r.lines[lineID]; line != nil && line.MatchEvidence != nil {
		return aiAnswer{evidence: line.MatchEvidence.AI, status: line.MatchEvidence.AIStatus}
	}
	return aiAnswer{}
}

func (r *classifyRun) setAnswer(lineID string, answer aiAnswer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answers[lineID] = answer
}

// identifyWithAI asks the AI about each line, in parallel up to the matcher's cap. With storeCustomerStage, each line's
// customer stage is stored as soon as its answer is in, so an import's progress can count it.
func (s *paymentMatchingService) identifyWithAI(ctx context.Context, run *classifyRun, lines []*banktransaction.BankTransaction, storeCustomerStage bool) error {
	directory := newCustomerDirectory(NewCustomerService(s.ServiceParams))
	slots := make(chan struct{}, s.PaymentPayerMatcher.parallelism())
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, line := range lines {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			defer func() {
				if recovered := recover(); recovered != nil {
					s.Logger.Error(ctx, "panic while asking the AI about a bank transaction", "error", fmt.Sprintf("%v", recovered), "bank_transaction_id", line.ID)
					run.setAnswer(line.ID, aiAnswer{status: types.AIStatusFailed})
				}
			}()
			answer := s.askAI(ctx, directory, line)
			run.setAnswer(line.ID, answer)
			if !storeCustomerStage {
				return
			}
			if err := s.saveCustomerStage(ctx, run, line, answer); err != nil {
				mu.Lock()
				firstErr = lo.Ternary(firstErr == nil, err, firstErr)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// askAI asks the AI who paid the line and what its narration says. A customer a person chose is passed along so the
// AI only reads the narration.
func (s *paymentMatchingService) askAI(ctx context.Context, directory customermatch.CustomerDirectory, line *banktransaction.BankTransaction) aiAnswer {
	req := paymentAssist{
		payerName:       lo.FromPtr(line.PayerName),
		narration:       lo.FromPtr(line.Narration),
		amount:          line.Amount.String(),
		currency:        line.Currency,
		knownCustomerID: lo.FromPtr(line.CustomerID),
	}
	evidence, status := s.PaymentPayerMatcher.Assist(ctx, directory, req)
	if status == types.AIStatusFailed || status == types.AIStatusTimedOut {
		s.Logger.Error(ctx, "AI reading of a bank transaction failed; classifying by rules only", "error", string(status), "bank_transaction_id", line.ID)
	}
	if evidence != nil {
		// A copy: the cached answer is shared across lines and runs.
		copied := *evidence
		evidence = &copied
	}
	return aiAnswer{evidence: evidence, status: status}
}

// saveCustomerStage stores whose money the line is, before its invoices are matched: the evidence with every signal,
// the suggested customer, and no classification yet.
func (s *paymentMatchingService) saveCustomerStage(ctx context.Context, run *classifyRun, line *banktransaction.BankTransaction, answer aiAnswer) error {
	decision := s.classifier.identifyCustomer(s.classifierInput(run, line, answer))
	stage := &banktransaction.BankTransaction{
		ID:                  line.ID,
		SuggestedCustomerID: lo.EmptyableToPtr(decision.customerID),
		MatchEvidence:       s.evidence(run, line, classifierResult{customer: decision, reasons: decision.reasons}, answer),
		BaseModel:           types.BaseModel{UpdatedAt: clock.Now()},
	}
	return s.BankTransactionRepo.SaveSuggestion(ctx, stage)
}

// classifierInput gathers one line's customer signals and the invoice numbers the AI read for it.
func (s *paymentMatchingService) classifierInput(run *classifyRun, line *banktransaction.BankTransaction, answer aiAnswer) classifierInput {
	in := classifierInput{
		line:        line,
		signals:     run.resolver.signals(line),
		open:        run.open,
		paid:        run.paid,
		duplicateOf: run.duplicates[line.ID],
		claimed:     run.claimed,
	}
	ai := answer.evidence
	if ai == nil {
		return in
	}
	if ai.CustomerID != "" {
		in.signals = append(in.signals, customerSignal{source: customerSourceAI, customerID: ai.CustomerID, detail: strings.TrimSpace(ai.Reason)})
	}
	if ai.Extracted != nil {
		in.aiReferences = append(in.aiReferences, ai.Extracted.InvoiceReferences...)
		for _, remittance := range ai.Extracted.RemittanceLines {
			in.aiReferences = append(in.aiReferences, remittance.InvoiceNumber)
		}
	}
	return in
}

// evidence explains a classification: every customer signal with its customer's name, the one used, the reasons, and
// how the AI call went. A line the AI could not read says it was classified by rules only.
func (s *paymentMatchingService) evidence(run *classifyRun, line *banktransaction.BankTransaction, result classifierResult, answer aiAnswer) *types.MatchEvidence {
	evidence := &types.MatchEvidence{
		CustomerSource:  string(result.customer.source),
		CustomerSignals: make([]types.CustomerSignal, 0, len(result.customer.signals)),
		Reasons:         result.reasons,
		AIStatus:        answer.status,
		AI:              answer.evidence,
		PayerGuessed:    line.Evidence().PayerGuessed,
	}
	for _, signal := range result.customer.signals {
		evidence.CustomerSignals = append(evidence.CustomerSignals, types.CustomerSignal{
			Source:       string(signal.source),
			CustomerID:   signal.customerID,
			CustomerName: run.resolver.names[signal.customerID],
			Detail:       signal.detail,
		})
	}
	switch answer.status {
	case types.AIStatusFailed, types.AIStatusTimedOut, types.AIStatusSkippedBudget:
		evidence.Reasons = append(evidence.Reasons, "AI unavailable; customer found by rules only")
	}
	return evidence
}

// displacedResult explains a line whose suggested invoices a confirmed line paid: with no other invoice proposed it is
// a DOUBLE_PAYMENT naming the line that paid them. A displacement found earlier is kept while that still holds.
func (s *paymentMatchingService) displacedResult(run *classifyRun, line *banktransaction.BankTransaction, result classifierResult, displaced *types.DisplacedBy) (classifierResult, *types.DisplacedBy) {
	found := lo.CoalesceOrEmpty(displaced, line.Evidence().DisplacedBy)
	if found == nil || len(result.candidates) > 0 || result.customerID == "" {
		return result, nil
	}
	displaced = &types.DisplacedBy{BankTransactionID: found.BankTransactionID, ValueDate: found.ValueDate, InvoiceIDs: found.InvoiceIDs}
	numbers := map[string]string{}
	for _, inv := range append(append([]*invoice.Invoice(nil), run.open...), run.paid...) {
		numbers[inv.ID] = lo.FromPtr(inv.InvoiceNumber)
	}
	displaced.InvoiceNumbers = lo.Map(displaced.InvoiceIDs, func(id string, _ int) string { return lo.CoalesceOrEmpty(numbers[id], id) })
	result.classification, result.rule = types.MatchClassificationDoublePayment, types.MatchRuleNone
	result.reasons = append([]string{fmt.Sprintf("%s already paid by the bank line of %s; check whether this is a second payment",
		strings.Join(displaced.InvoiceNumbers, ", "), displaced.ValueDate.Format("2 Jan 2006"))}, result.reasons...)
	return result, displaced
}

// needsAI reports a result whose customer the rules could not settle, which an AI reading may help with.
func (s *paymentMatchingService) needsAI(result classifierResult) bool {
	return result.classification == types.MatchClassificationUnknownCustomer || result.classification == types.MatchClassificationCustomerUnclear
}

func (s *paymentMatchingService) classifierInvoices(ctx context.Context, customerIDs []string) ([]*invoice.Invoice, []*invoice.Invoice, error) {
	scopes := lo.Ternary(len(customerIDs) == 0, []string{""}, customerIDs)
	var open, paid []*invoice.Invoice
	paidSince := clock.Now().Add(-classifierPaidLookback)
	for _, customerID := range scopes {
		openFilter := types.NewNoLimitInvoiceFilter()
		openFilter.CustomerID = customerID
		openFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
		openFilter.AmountRemainingGt = lo.ToPtr(decimal.Zero)
		openFilter.SkipLineItems = true
		owing, err := s.InvoiceRepo.List(ctx, openFilter)
		if err != nil {
			return nil, nil, err
		}
		open = append(open, lo.Filter(owing, func(inv *invoice.Invoice, _ int) bool { return inv.PaymentStatus != types.PaymentStatusSucceeded })...)

		paidFilter := types.NewNoLimitInvoiceFilter()
		paidFilter.CustomerID = customerID
		paidFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
		paidFilter.PaymentStatus = []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusOverpaid}
		paidFilter.UpdatedAtGTE = &paidSince
		paidFilter.SkipLineItems = true
		settled, err := s.InvoiceRepo.List(ctx, paidFilter)
		if err != nil {
			return nil, nil, err
		}
		paid = append(paid, settled...)
	}
	return open, paid, nil
}

// pendingLines are the environment's PENDING lines, oldest value date first.
func (s *paymentMatchingService) pendingLines(ctx context.Context) ([]*banktransaction.BankTransaction, error) {
	filter := types.NewNoLimitBankTransactionFilter()
	filter.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	return s.BankTransactionRepo.List(ctx, filter)
}

// duplicates maps each line to an earlier PENDING one with the same amount, value date and narration.
func (s *paymentMatchingService) duplicates(open []*banktransaction.BankTransaction) map[string]string {
	firstByKey := map[string]string{}
	result := map[string]string{}
	for _, line := range open {
		key := strings.Join([]string{
			line.Currency, line.Amount.String(), line.ValueDate.Format("2006-01-02"),
			strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.Narration))),
		}, "|")
		if first, ok := firstByKey[key]; ok {
			result[line.ID] = first
			continue
		}
		firstByKey[key] = line.ID
	}
	return result
}

// claim records the invoices a result proposes to settle in full, so a later line naming them is a double payment.
func (s *paymentMatchingService) claim(claimed map[string]string, line *banktransaction.BankTransaction, result classifierResult) {
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationMultipleInvoices, types.MatchClassificationOverpayment:
	default:
		return
	}
	for _, c := range result.candidates {
		if c.AmountToApply == c.RemainingSeen {
			claimed[c.InvoiceID] = line.ID
		}
	}
}

func (s *paymentMatchingService) saveSuggestion(ctx context.Context, line *banktransaction.BankTransaction, result classifierResult, evidence *types.MatchEvidence, now time.Time) error {
	evidence.Confidence, evidence.RuleFired = lo.ToPtr(ruleConfidence[result.rule]), result.rule
	evidence.Candidates = result.candidates
	suggestion := &banktransaction.BankTransaction{
		ID:                    line.ID,
		Classification:        &result.classification,
		ClassificationVersion: lo.ToPtr(paymentClassifierVersion),
		ClassifiedAt:          &now,
		SuggestedCustomerID:   lo.EmptyableToPtr(result.customerID),
		SuggestedSplit:        s.suggestedSplit(line, result),
		MatchEvidence:         evidence,
		BaseModel:             types.BaseModel{UpdatedAt: now},
	}
	return s.BankTransactionRepo.SaveSuggestion(ctx, suggestion)
}

// suggestedSplit turns a match into where the money would go: its invoices, and what is left as the customer's credit.
// Results that need a person's choice (ambiguous, unclear, unknown, double payment, currency mismatch) suggest none.
func (s *paymentMatchingService) suggestedSplit(line *banktransaction.BankTransaction, result classifierResult) *types.BankTransactionSplit {
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationLikelyMatch, types.MatchClassificationMultipleInvoices,
		types.MatchClassificationPartialPayment, types.MatchClassificationOverpayment:
	default:
		return nil
	}
	split := &types.BankTransactionSplit{Lines: []types.BankTransactionSplitLine{}}
	placed := decimal.Zero
	for _, c := range result.candidates {
		amount, err := decimal.NewFromString(c.AmountToApply)
		if err != nil || !amount.IsPositive() {
			continue
		}
		split.Lines = append(split.Lines, types.BankTransactionSplitLine{InvoiceID: c.InvoiceID, Amount: amount})
		placed = placed.Add(amount)
	}
	if len(split.Lines) == 0 {
		return nil
	}
	split.CreditAmount = decimal.Max(line.Amount.Sub(placed), decimal.Zero)
	return split
}

func (s *paymentMatchingService) ConfirmBatch(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ids := lo.Uniq(req.IDs)
	if len(ids) == 0 {
		var err error
		if ids, err = s.exactSuggestions(ctx, req); err != nil {
			return nil, err
		}
	}
	resp := &dto.ConfirmBatchResponse{Items: make([]*dto.ConfirmBatchItem, 0, len(ids))}
	for _, id := range ids {
		item := s.confirmSuggestion(ctx, id, req.Currency)
		switch item.Result {
		case batchConfirmed:
			resp.Confirmed++
		case batchAlreadyConfirmed:
			resp.AlreadyConfirmed++
		case batchSkipped:
			resp.Skipped++
		default:
			resp.Failed++
		}
		resp.Items = append(resp.Items, item)
	}
	return resp, nil
}

// exactSuggestions are the PENDING EXACT_MATCH lines received in the request's range.
func (s *paymentMatchingService) exactSuggestions(ctx context.Context, req dto.ConfirmBatchRequest) ([]string, error) {
	var ids []string
	for offset := 0; ; offset += confirmBatchPageSize {
		filter := &types.TransactionFilter{
			QueryFilter:     types.NewDefaultQueryFilter(),
			View:            types.PaymentViewNeedsReview,
			Kind:            types.TransactionKindBankTransaction,
			Classifications: []types.MatchClassification{types.MatchClassificationExactMatch},
			ReceivedFrom:    req.ReceivedFrom,
			ReceivedTo:      req.ReceivedTo,
			Currency:        req.Currency,
		}
		filter.Limit, filter.Offset = lo.ToPtr(confirmBatchPageSize), lo.ToPtr(offset)
		page, err := s.TransactionRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		ids = append(ids, lo.Map(page.Items, func(ref paymentmatching.TransactionRef, _ int) string { return ref.ID })...)
		if len(page.Items) < confirmBatchPageSize {
			return ids, nil
		}
	}
}

// confirmSuggestion confirms one line as it stands, only when it is still an exact suggestion under its lock.
func (s *paymentMatchingService) confirmSuggestion(ctx context.Context, id, currency string) *dto.ConfirmBatchItem {
	item := &dto.ConfirmBatchItem{ID: id}
	result, err := s.confirm(ctx, id, dto.ConfirmBankTransactionRequest{}, &exactSuggestion{currency: currency})
	if err != nil {
		item.Result, item.Error = batchFailed, err.Error()
		return item
	}
	item.Result = result
	return item
}

func (s *paymentMatchingService) InvoiceCandidates(ctx context.Context, invoiceID string) (*dto.InvoicePaymentCandidatesResponse, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = []string{invoiceID}
	filter.SkipLineItems = true
	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(invoices) == 0 {
		return nil, ierr.NewError("invoice not found").WithHint("Invoice not found").Mark(ierr.ErrNotFound)
	}
	inv := invoices[0]
	resp := &dto.InvoicePaymentCandidatesResponse{InvoiceID: inv.ID, Items: []*dto.InvoicePaymentCandidate{}}
	if inv.InvoiceStatus != types.InvoiceStatusFinalized || !inv.AmountRemaining.IsPositive() {
		return resp, nil
	}

	pending := types.NewNoLimitBankTransactionFilter()
	pending.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	pending.Currency = inv.Currency
	open, err := s.BankTransactionRepo.List(ctx, pending)
	if err != nil {
		return nil, err
	}
	resolver, err := s.newCustomerResolver(ctx, open, []*invoice.Invoice{inv}, true)
	if err != nil {
		return nil, err
	}

	type scored struct {
		line    *banktransaction.BankTransaction
		score   int
		reasons []string
	}
	var matches []scored
	for _, line := range open {
		var strongest customerSignal
		if signals := resolver.signals(line); len(signals) > 0 {
			strongest = signals[0]
		}
		if strongest.customerID != "" && strongest.customerID != inv.CustomerID {
			continue
		}
		candidate := scored{line: line}
		if strongest.customerID == inv.CustomerID {
			candidate.score += 2
			candidate.reasons = append(candidate.reasons, s.classifier.customerReason(strongest.source))
		}
		if line.Amount.Equal(inv.AmountRemaining) {
			candidate.score += 3
			candidate.reasons = append(candidate.reasons, "exact amount")
		}
		if s.classifier.mentions(inv, s.classifier.referenceTokens(lo.FromPtr(line.Narration))) != referenceNone {
			candidate.score += 5
			candidate.reasons = append(candidate.reasons, "invoice number in the narration")
		}
		if candidate.score == 0 {
			continue
		}
		matches = append(matches, candidate)
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	matches = matches[:min(len(matches), invoiceCandidatesMax)]

	items, err := s.bankResponses(ctx, lo.Map(matches, func(m scored, _ int) *banktransaction.BankTransaction { return m.line }))
	if err != nil {
		return nil, err
	}
	for i, m := range matches {
		resp.Items = append(resp.Items, &dto.InvoicePaymentCandidate{
			BankTransaction: items[i],
			AmountToApply:   decimal.Min(m.line.Amount, inv.AmountRemaining),
			Reasons:         m.reasons,
		})
	}
	return resp, nil
}

func (s *paymentMatchingService) ListCustomerAliases(ctx context.Context, customerID string, filter *types.QueryFilter) (*dto.ListCustomerAliasesResponse, error) {
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	if filter.Limit == nil {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	aliases, total, err := s.CustomerAliasRepo.List(ctx, customerID, filter.GetLimit(), filter.GetOffset())
	if err != nil {
		return nil, err
	}
	names, err := s.customerNames(ctx, lo.Uniq(lo.Map(aliases, func(a *paymentmatching.CustomerAlias, _ int) string { return a.CustomerID })))
	if err != nil {
		return nil, err
	}
	resp := &dto.ListCustomerAliasesResponse{
		Items:      make([]*dto.CustomerAliasResponse, 0, len(aliases)),
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}
	for _, a := range aliases {
		resp.Items = append(resp.Items, &dto.CustomerAliasResponse{
			ID:         a.ID,
			Customer:   s.customerRef(&a.CustomerID, names),
			Kind:       a.Kind,
			Value:      a.ValueNormalized,
			SourceType: a.SourceType,
			SourceID:   a.SourceID,
			CreatedBy:  a.CreatedBy,
			CreatedAt:  a.CreatedAt,
		})
	}
	return resp, nil
}

func (s *paymentMatchingService) DeleteCustomerAlias(ctx context.Context, aliasID string) error {
	return s.CustomerAliasRepo.Delete(ctx, aliasID)
}

// learnPayer remembers the payer details of a line a person confirmed for a customer, so the next line from that payer
// resolves to the customer: the payer's account, and its name only when it came from a payer column rather than a guess
// from the narration, and never a generic one. A failure is logged: the money is placed.
func (s *paymentMatchingService) learnPayer(ctx context.Context, line *banktransaction.BankTransaction, customerID string) {
	if customerID == "" {
		return
	}
	values := map[types.CustomerAliasKind]string{
		types.CustomerAliasKindAccount: strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount))),
	}
	if name := s.normalizeName(lo.FromPtr(line.PayerName)); !s.payerNameGuessed(line) && s.isSpecificName(name) {
		values[types.CustomerAliasKindName] = name
	}
	for kind, value := range values {
		if value == "" {
			continue
		}
		alias := &paymentmatching.CustomerAlias{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER_ALIAS),
			CustomerID:      customerID,
			Kind:            kind,
			ValueNormalized: value,
			SourceType:      lo.ToPtr(types.CustomerAliasSourceBankTransaction),
			SourceID:        &line.ID,
			BaseModel:       types.GetDefaultBaseModel(ctx),
		}
		if err := s.CustomerAliasRepo.Create(ctx, alias); err != nil {
			s.Logger.Error(ctx, "failed to learn the payer alias", "error", err, "bank_transaction_id", line.ID, "kind", kind)
		}
	}
}

// forgetPayer drops the aliases a line taught for a customer when its confirmation is undone; best effort.
func (s *paymentMatchingService) forgetPayer(ctx context.Context, lineID, customerID string) {
	if customerID == "" {
		return
	}
	if err := s.CustomerAliasRepo.DeactivateLearned(ctx, lineID, customerID); err != nil {
		s.Logger.Error(ctx, "failed to forget the payer aliases", "error", err, "bank_transaction_id", lineID)
	}
}

// payerNameGuessed reports a payer name the statement import read out of the narration.
func (s *paymentMatchingService) payerNameGuessed(line *banktransaction.BankTransaction) bool {
	return line.Evidence().PayerGuessed
}

// isSpecificName is a name of at least three letters with a word that is not generic banking text.
func (s *paymentMatchingService) isSpecificName(name string) bool {
	if len(strings.ReplaceAll(name, " ", "")) < 3 {
		return false
	}
	return lo.SomeBy(strings.Fields(name), func(word string) bool { return !genericPayerWords[word] })
}

// bankResponses builds the responses for lines: names, invoice numbers, the payments a confirmation wrote, whether it
// can be undone, and whether the line is still being classified.
func (s *paymentMatchingService) bankResponses(ctx context.Context, lines []*banktransaction.BankTransaction) ([]*dto.BankTransactionResponse, error) {
	if len(lines) == 0 {
		return []*dto.BankTransactionResponse{}, nil
	}
	confirmedIDs := lo.FilterMap(lines, func(l *banktransaction.BankTransaction, _ int) (string, bool) {
		return l.ID, l.ReconciliationStatus == types.BankTransactionStatusConfirmed
	})
	paymentsByLine, err := s.linePayments(ctx, confirmedIDs)
	if err != nil {
		return nil, err
	}
	blockers, err := s.undoBlockers(ctx, paymentsByLine)
	if err != nil {
		return nil, err
	}
	var customerIDs, invoiceIDs []string
	for _, line := range lines {
		customerIDs = append(customerIDs, lo.FromPtr(line.CustomerID), lo.FromPtr(line.SuggestedCustomerID))
		for _, split := range []*types.BankTransactionSplit{line.Split, line.SuggestedSplit} {
			if split == nil {
				continue
			}
			for _, l := range split.Lines {
				invoiceIDs = append(invoiceIDs, l.InvoiceID)
			}
		}
		for _, c := range line.Evidence().Candidates {
			invoiceIDs = append(invoiceIDs, c.InvoiceID)
		}
		for _, p := range paymentsByLine[line.ID] {
			if p.DestinationType == types.PaymentDestinationTypeInvoice {
				invoiceIDs = append(invoiceIDs, p.DestinationID)
			}
		}
	}
	names, err := s.customerNames(ctx, lo.Uniq(lo.Compact(customerIDs)))
	if err != nil {
		return nil, err
	}
	numbers, err := s.invoiceNumbers(ctx, lo.Uniq(invoiceIDs))
	if err != nil {
		return nil, err
	}
	processingFiles := lo.SliceToMap(s.PaymentReclassifier.processingFiles(ctx), func(sha string) (string, bool) { return sha, true })

	responses := make([]*dto.BankTransactionResponse, 0, len(lines))
	for _, line := range lines {
		resp := &dto.BankTransactionResponse{
			ID: line.ID, FileName: line.FileName, FileSHA256: line.FileSHA256,
			Amount: line.Amount, Currency: line.Currency, ValueDate: line.ValueDate,
			Narration: line.Narration, PayerName: line.PayerName, PayerAccount: line.PayerAccount,
			ReconciliationStatus: line.ReconciliationStatus,
			Processing:           line.IsPending() && line.Classification == nil && processingFiles[lo.FromPtr(line.FileSHA256)],
			Match:                s.matchResponse(line, names, numbers),
			Customer:             s.customerRef(line.CustomerID, names),
			Split:                s.splitResponse(line.Split, numbers),
			Payments:             make([]*dto.BankTransactionPaymentResponse, 0),
			ConfirmedBy:          line.ConfirmedBy, ConfirmedAt: line.ConfirmedAt,
			DuplicateOf: line.DuplicateOfID,
			CreatedAt:   line.CreatedAt, UpdatedAt: line.UpdatedAt,
		}
		if line.ReconciliationStatus == types.BankTransactionStatusIgnored {
			// An ignored line changes only when reopened, so its last update is the ignore (the audit log has every one).
			resp.Ignore = &dto.BankTransactionIgnoreResponse{Reason: lo.FromPtr(line.IgnoreReason), By: line.UpdatedBy, At: lo.ToPtr(line.UpdatedAt)}
		}
		for _, p := range paymentsByLine[line.ID] {
			resp.Payments = append(resp.Payments, &dto.BankTransactionPaymentResponse{
				ID: p.ID, DestinationType: p.DestinationType, DestinationID: p.DestinationID, InvoiceNumber: numbers[p.DestinationID],
				Amount: p.Amount, Currency: p.Currency, PaymentStatus: p.PaymentStatus,
			})
		}
		if line.ReconciliationStatus == types.BankTransactionStatusConfirmed {
			resp.CanUndo, resp.UndoBlockedReason = blockers[line.ID] == "", lo.EmptyableToPtr(blockers[line.ID])
		}
		responses = append(responses, resp)
	}
	return responses, nil
}

func (s *paymentMatchingService) matchResponse(line *banktransaction.BankTransaction, names, numbers map[string]string) *dto.PaymentMatchResponse {
	if line.Classification == nil {
		return nil
	}
	return &dto.PaymentMatchResponse{
		Classification:    *line.Classification,
		Confidence:        lo.FromPtr(line.Evidence().Confidence),
		RuleFired:         line.Evidence().RuleFired,
		Version:           lo.FromPtr(line.ClassificationVersion),
		ClassifiedAt:      line.ClassifiedAt,
		SuggestedCustomer: s.customerRef(line.SuggestedCustomerID, names),
		SuggestedSplit:    s.splitResponse(line.SuggestedSplit, numbers),
		Evidence:          line.MatchEvidence,
		Candidates:        lo.Ternary(line.Evidence().Candidates == nil, []types.MatchCandidate{}, line.Evidence().Candidates),
	}
}

func (s *paymentMatchingService) splitResponse(split *types.BankTransactionSplit, numbers map[string]string) *dto.BankTransactionSplitResponse {
	if split == nil {
		return nil
	}
	resp := &dto.BankTransactionSplitResponse{
		Lines:            make([]dto.BankTransactionSplitLineResponse, 0, len(split.Lines)),
		CreditAmount:     split.CreditAmount,
		WrittenOffAmount: split.WrittenOffAmount,
	}
	for _, l := range split.Lines {
		resp.Lines = append(resp.Lines, dto.BankTransactionSplitLineResponse{InvoiceID: l.InvoiceID, InvoiceNumber: numbers[l.InvoiceID], Amount: l.Amount})
	}
	return resp
}

func (s *paymentMatchingService) customerRef(id *string, names map[string]string) *dto.PaymentCustomer {
	if id == nil || *id == "" {
		return nil
	}
	return &dto.PaymentCustomer{ID: *id, Name: names[*id]}
}

func (s *paymentMatchingService) invoiceNumbers(ctx context.Context, ids []string) (map[string]string, error) {
	result := map[string]string{}
	if len(ids) == 0 {
		return result, nil
	}
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = ids
	filter.SkipLineItems = true
	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, inv := range invoices {
		result[inv.ID] = lo.FromPtr(inv.InvoiceNumber)
	}
	return result, nil
}

func (s *paymentMatchingService) customerNames(ctx context.Context, ids []string) (map[string]string, error) {
	result := map[string]string{}
	if len(ids) == 0 {
		return result, nil
	}
	filter := types.NewNoLimitCustomerFilter()
	filter.CustomerIDs = ids
	customers, err := s.CustomerRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		result[c.ID] = c.Name
	}
	return result, nil
}

// normalizeName upper-cases a name, keeps letters and digits, and drops legal-form words: "Juniper Energy Pvt. Ltd" →
// "JUNIPER ENERGY".
func (s *paymentMatchingService) normalizeName(name string) string {
	var words []string
	for _, word := range strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool {
		return !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) {
		if !nameSuffixes[word] {
			words = append(words, word)
		}
	}
	return strings.Join(words, " ")
}

// customerResolver finds the customers a line's own details name: chosen by a person, a learned alias, a unique
// customer whose name the payer's name starts with.
type customerResolver struct {
	service   *paymentMatchingService
	aliases   map[types.CustomerAliasKind]map[string]string
	byName    map[string]string
	ambiguous map[string]bool
	// names are the loaded customers' names, for the evidence.
	names map[string]string
}

// newCustomerResolver loads the aliases these lines' payer details map to, and the names of the customers of these
// invoices (the only customers a line can be matched to), not every customer of the environment.
// newCustomerResolver reads the aliases the lines' payers have and the names of the invoices' customers. A narrowed
// run (some customers' invoices only) also reads the environment's customers sharing those names, so a name two
// customers share stays ambiguous there too.
func (s *paymentMatchingService) newCustomerResolver(ctx context.Context, lines []*banktransaction.BankTransaction, invoices []*invoice.Invoice, narrowed bool) (*customerResolver, error) {
	r := &customerResolver{service: s, aliases: map[types.CustomerAliasKind]map[string]string{}, byName: map[string]string{}, ambiguous: map[string]bool{}, names: map[string]string{}}

	values := map[types.CustomerAliasKind][]string{}
	for _, line := range lines {
		values[types.CustomerAliasKindName] = append(values[types.CustomerAliasKindName], s.normalizeName(lo.FromPtr(line.PayerName)))
		values[types.CustomerAliasKindAccount] = append(values[types.CustomerAliasKindAccount], strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount))))
	}
	for kind, list := range values {
		found, err := s.CustomerAliasRepo.Find(ctx, kind, lo.Uniq(lo.Compact(list)))
		if err != nil {
			return nil, err
		}
		r.aliases[kind] = found
	}

	customerIDs := lo.Uniq(lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.CustomerID }))
	if len(customerIDs) == 0 {
		return r, nil
	}
	filter := types.NewNoLimitCustomerFilter()
	filter.CustomerIDs = customerIDs
	customers, err := s.CustomerRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		r.addName(c)
	}
	if narrowed {
		if err := r.addNamesakes(ctx, customers); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// addNamesakes marks the names of these customers ambiguous when another customer of the environment has the same.
func (r *customerResolver) addNamesakes(ctx context.Context, customers []*customer.Customer) error {
	for _, c := range customers[:min(len(customers), resolverNamesakeLookups)] {
		name := r.service.normalizeName(c.Name)
		if name == "" {
			continue
		}
		filter := types.NewCustomerFilter()
		filter.Q = strings.TrimSpace(c.Name)
		filter.Limit = lo.ToPtr(resolverNamesakeLookups)
		namesakes, err := r.service.CustomerRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, other := range namesakes {
			if other.ID != c.ID && r.service.normalizeName(other.Name) == name {
				r.ambiguous[name] = true
			}
		}
	}
	return nil
}

func (r *customerResolver) addName(c *customer.Customer) {
	r.names[c.ID] = c.Name
	name := r.service.normalizeName(c.Name)
	if name == "" {
		return
	}
	if existing, ok := r.byName[name]; ok && existing != c.ID {
		r.ambiguous[name] = true
		return
	}
	r.byName[name] = c.ID
}

// signals are the customers the line's own details name: the customer a person chose, a learned alias (account, then
// email, then name) and a customer whose name the payer's name equals.
func (r *customerResolver) signals(line *banktransaction.BankTransaction) []customerSignal {
	if line.CustomerID != nil && *line.CustomerID != "" {
		return []customerSignal{{source: customerSourcePayment, customerID: *line.CustomerID, detail: "chosen by a person"}}
	}

	var signals []customerSignal
	name := r.service.normalizeName(lo.FromPtr(line.PayerName))
	lookups := []struct {
		kind  types.CustomerAliasKind
		value string
	}{
		{types.CustomerAliasKindAccount, strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount)))},
		{types.CustomerAliasKindName, name},
	}
	for _, l := range lookups {
		if l.value == "" {
			continue
		}
		if customerID := r.aliases[l.kind][l.value]; customerID != "" {
			signals = append(signals, customerSignal{source: customerSourceAlias, customerID: customerID, detail: strings.ToLower(string(l.kind)) + " " + l.value})
			break
		}
	}

	// The payer's name, or its first two words or more, equals one customer's name.
	words := strings.Fields(name)
	for n := len(words); n >= 2 || (n == 1 && len(words) == 1); n-- {
		candidate := strings.Join(words[:n], " ")
		if r.ambiguous[candidate] {
			break
		}
		if customerID := r.byName[candidate]; customerID != "" {
			signals = append(signals, customerSignal{source: customerSourceName, customerID: customerID, detail: "payer name " + candidate})
			break
		}
	}
	return signals
}
