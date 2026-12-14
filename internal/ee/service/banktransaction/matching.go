package banktransaction

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// PaymentMatchingService runs the transactions surface: bank statement lines staged in bank_transactions, matched to
// a customer and that customer's invoices, edited and confirmed by a person; and the payments no bank line wrote.
type PaymentMatchingService interface {
	// ListTransactions pages bank lines in any status, newest money first.
	ListTransactions(ctx context.Context, filter *types.TransactionFilter) (*dto.ListTransactionsResponse, error)
	GetBankTransaction(ctx context.Context, id string) (*dto.BankTransactionResponse, error)
	// UpdateBankTransaction sets the person's customer and split on a PENDING line.
	UpdateBankTransaction(ctx context.Context, id string, req dto.UpdateBankTransactionRequest) (*dto.BankTransactionResponse, error)
	// Confirm writes a PENDING line's money into payments on its invoices in one transaction.
	Confirm(ctx context.Context, id string, req dto.ConfirmBankTransactionRequest) (*dto.BankTransactionResponse, error)
	// ConfirmBatch confirms exact suggestions, each line in its own transaction.
	ConfirmBatch(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error)
	// Reopen undoes a confirmation (unless synced to an external provider), an ignore or a duplicate mark.
	Reopen(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error)
	Ignore(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error)
	MarkDuplicate(ctx context.Context, id string, req dto.MarkDuplicateRequest) (*dto.BankTransactionResponse, error)
	InvoiceCandidates(ctx context.Context, invoiceID string) (*dto.InvoicePaymentCandidatesResponse, error)
	ListCustomerAliases(ctx context.Context, customerID string, filter *types.QueryFilter) (*dto.ListCustomerAliasesResponse, error)
	DeleteCustomerAlias(ctx context.Context, aliasID string) error

	// IdentifyStatementLines and ClassifyStatement are a statement file's classification steps, run by its Temporal
	// workflow.
	IdentifyStatementLines(ctx context.Context, fileSHA256 string) (int, error)
	ClassifyStatement(ctx context.Context, fileSHA256 string, since time.Time) error
	// RematchCustomers matches the customers' PENDING lines again after their invoices changed, run by the
	// environment's rematch workflow.
	RematchCustomers(ctx context.Context, customerIDs []string) error
}

type paymentMatchingService struct {
	service.ServiceParams
	matcher    *payerMatcher
	classifier *paymentClassifier
	statementRuns
}

// NewPaymentMatchingService builds the process's one matching service: its AI matcher holds the answer cache and the
// per-environment budget, so the import service and the Temporal activities share this instance.
func NewPaymentMatchingService(params service.ServiceParams, customerMatch customermatch.CustomerMatchServiceInterface) PaymentMatchingService {
	return &paymentMatchingService{ServiceParams: params, matcher: newPayerMatcher(customerMatch, params.Config), classifier: &paymentClassifier{}}
}

const (
	// classifierPaidLookback bounds how far back settled invoices are read to spot a line for an invoice already paid.
	classifierPaidLookback = 180 * 24 * time.Hour
	// confirmBatchPageSize is how many exact suggestions one batch page reads.
	confirmBatchPageSize = 200
	// confirmBatchMax caps the lines one batch request confirms when it names none, as many as it may name; the
	// response's has_more asks for another request.
	confirmBatchMax = 500
	// invoiceCandidatesMax caps the bank lines one invoice's payment candidates list.
	invoiceCandidatesMax = 50
	// resolverNamesakeLookups bounds the customers a narrowed run checks for namesakes, and the namesakes read per name.
	resolverNamesakeLookups = 50
	// resolverPayerNamesakes bounds the customers read for the payers' names in one run; resolverMinPrefix is the
	// shortest first word of a payer's name worth reading customers for.
	resolverPayerNamesakes = 1000
	// resolverLookupChunk is how many ids or name prefixes one customer query binds.
	resolverLookupChunk = 5000
	resolverMinPrefix   = 2
	// classifyReferenceLookups bounds the invoice-number lookups a customer-scoped run makes for numbered narration
	// tokens of at least classifyReferenceMinLength characters, each reading at most classifyReferenceMatches invoices.
	classifyReferenceLookups   = 100
	classifyReferenceMinLength = 4
	classifyReferenceMatches   = 20
	// batch results
	batchConfirmed        = "confirmed"
	batchAlreadyConfirmed = "already_confirmed"
	batchSkipped          = "skipped"
	batchFailed           = "failed"
	// batchWouldConfirm is a dry run's result for a line that qualifies.
	batchWouldConfirm = "would_confirm"
)

// genericPayerWords never name a payer on their own, so a name made only of them is never learned; they are compared
// with names normalized by customerdirectory.NormalizeName.
var genericPayerWords = map[string]bool{
	"cash": true, "deposit": true, "dep": true, "transfer": true, "trf": true, "neft": true, "rtgs": true, "imps": true,
	"upi": true, "ach": true, "wire": true, "cheque": true, "chq": true, "check": true, "credit": true, "cr": true,
	"payment": true, "payments": true, "inward": true, "remittance": true, "swift": true, "bank": true, "interest": true,
	"refund": true, "reversal": true, "online": true, "mobile": true, "branch": true, "atm": true, "pos": true,
}

func (s *paymentMatchingService) UpdateBankTransaction(ctx context.Context, id string, req dto.UpdateBankTransactionRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var edited *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "edited")
		}
		edit := bankline.NewBuilder(line)
		if req.CustomerID != nil {
			customerID := strings.TrimSpace(*req.CustomerID)
			if customerID != "" {
				if _, err := s.CustomerRepo.Get(txCtx, customerID); err != nil {
					return err
				}
			}
			edit.WithCustomerID(lo.EmptyableToPtr(customerID))
		}
		if req.Split != nil {
			staged := edit.Build()
			if _, err := s.checkSplit(txCtx, staged, staged.ChosenCustomerID(), req.Split); err != nil {
				return err
			}
			edit.WithSplit(req.Split)
			// The split was checked against this customer: it stays with the split when the suggestion changes.
			if staged.CustomerID == nil {
				edit.WithCustomerID(lo.EmptyableToPtr(staged.ChosenCustomerID()))
			}
		}
		// A saved split made for the previous customer is cleared when it no longer fits the new one.
		if req.CustomerID != nil && req.Split == nil && line.Split != nil {
			staged := edit.Build()
			_, err := s.checkSplit(txCtx, staged, staged.ChosenCustomerID(), staged.Split)
			switch {
			case ierr.IsValidation(err) || ierr.IsNotFound(err) || ierr.IsVersionConflict(err):
				edit.WithSplit(nil)
			case err != nil:
				return err
			}
		}
		edited = edit.WithUpdatedAt(clock.Now()).Build()
		return s.BankTransactionRepo.Update(txCtx, edited)
	})
	if err != nil {
		return nil, err
	}
	// The edit committed: what follows runs without the request's cancellation and only logs its failures.
	ctx = context.WithoutCancel(ctx)
	if req.CustomerID != nil {
		// The suggestion was made for the matcher's customer: suggest again for the person's, after the commit.
		if err := s.classify(ctx, classifyScope{lineIDs: []string{id}}); err != nil {
			s.Logger.Error(ctx, "failed to suggest again after a person chose the customer", "error", err, "bank_transaction_id", id)
		}
	}
	return s.committedResponse(ctx, edited), nil
}

func (s *paymentMatchingService) Ignore(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var ignored *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "ignored")
		}
		line = bankline.NewBuilder(line).Ignore(req.Reason, clock.Now()).Build()
		ignored = line
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionIgnored), line)
	})
	if err != nil {
		return nil, err
	}
	return s.committedResponse(ctx, ignored), nil
}

func (s *paymentMatchingService) MarkDuplicate(ctx context.Context, id string, req dto.MarkDuplicateRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.DuplicateOfID == id {
		return nil, ierr.NewError("a line cannot duplicate itself").WithHint("Name the earlier line this one repeats").Mark(ierr.ErrValidation)
	}
	var duplicate *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		original, err := s.BankTransactionRepo.Get(txCtx, req.DuplicateOfID)
		if err != nil {
			return err
		}
		if original.ReconciliationStatus == types.BankTransactionStatusDuplicate {
			return ierr.NewError("the named line is itself a duplicate").
				WithHint("Name the original line, not a duplicate of it").
				Mark(ierr.ErrValidation)
		}
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !line.IsPending() {
			return s.notPending(line, "marked duplicate")
		}
		line = bankline.NewBuilder(line).MarkDuplicate(req.DuplicateOfID, clock.Now()).Build()
		duplicate = line
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionMarkedDuplicate), line)
	})
	if err != nil {
		return nil, err
	}
	return s.committedResponse(ctx, duplicate), nil
}

// notPending is the 409 for an action only a PENDING line allows.
func (s *paymentMatchingService) notPending(line *bankline.BankTransaction, action string) error {
	return ierr.NewErrorf("bank transaction is %s", line.ReconciliationStatus).
		WithHintf("Only a pending line can be %s; reopen it first", action).
		WithReportableDetails(map[string]any{"bank_transaction_id": line.ID, "reconciliation_status": line.ReconciliationStatus}).
		Mark(ierr.ErrVersionConflict)
}

// checkSplit checks a split against the line and the customer: its shape, and that every invoice is the customer's,
// finalized, in the line's currency and owes at least its amount. A credit needs a customer. It returns the invoices
// by id.
func (s *paymentMatchingService) checkSplit(ctx context.Context, line *bankline.BankTransaction, customerID string, split *types.BankTransactionSplit) (map[string]*invoice.Invoice, error) {
	if err := split.Validate(line.Amount, line.Currency); err != nil {
		return nil, err
	}
	if customerID == "" && len(split.Lines) > 0 {
		return nil, ierr.NewError("choose the customer first").
			WithHint("A split to invoices needs the line's customer").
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

// isPurchasedCredit reports an invoice for purchased wallet credit: paying it completes the credit grant, which an
// undo cannot take back, so bank lines never pay one.
func isPurchasedCredit(inv *invoice.Invoice) bool {
	return inv.Metadata != nil && inv.Metadata["wallet_transaction_id"] != ""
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
	case isPurchasedCredit(inv):
		return ierr.NewErrorf("invoice %s is for purchased credit", l.InvoiceID).
			WithHint("Credit purchase invoices cannot be paid from a bank line yet; pay it through its checkout").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	case !types.IsMatchingCurrency(inv.Currency, currency):
		return ierr.NewErrorf("invoice %s is in %s, the line in %s", l.InvoiceID, inv.Currency, currency).WithHint("Choose an invoice in the line's currency").WithReportableDetails(details).Mark(ierr.ErrValidation)
	case l.Amount.GreaterThan(inv.AmountDue):
		return ierr.NewErrorf("invoice %s is for %s, less than %s", l.InvoiceID, inv.AmountDue, l.Amount).
			WithHint("Put no more on an invoice than it owes; write off the rest, which stays on the line not applied").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	case l.Amount.GreaterThan(inv.AmountRemaining):
		// It fit the invoice; other payments since then took the room, so it is a conflict, not a bad request.
		return ierr.NewErrorf("invoice %s owes %s, less than %s", l.InvoiceID, inv.AmountRemaining, l.Amount).
			WithHint("Put no more on an invoice than it owes; write off the rest, which stays on the line not applied").
			WithReportableDetails(details).
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}
