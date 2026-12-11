package banktransaction

import (
	"cmp"
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

func (s *paymentMatchingService) ListTransactions(ctx context.Context, filter *types.TransactionFilter) (*dto.ListTransactionsResponse, error) {
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	filter.SplitLists()
	if !filter.View.Valid() {
		return nil, ierr.NewErrorf("unknown view %q", filter.View).
			WithHint("view is one of all, needs_review, matched, excluded").
			Mark(ierr.ErrValidation)
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	filter.ProcessingFiles = s.PaymentReclassifier.processingFiles(ctx)
	if err := s.addSearchTransactionKeys(ctx, filter); err != nil {
		return nil, err
	}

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

// addSearchTransactionKeys turns q into the transaction key each remembered bank account would have stored for it, so
// a statement's own transaction id finds its line (only its hash is stored).
func (s *paymentMatchingService) addSearchTransactionKeys(ctx context.Context, filter *types.TransactionFilter) error {
	search := strings.TrimSpace(filter.Q)
	if search == "" {
		return nil
	}
	accounts, err := s.hooks.bankStatementAccounts(ctx)
	if err != nil {
		return err
	}
	parser := &statementParser{}
	for account := range accounts.Accounts {
		filter.SearchTransactionKeys = append(filter.SearchTransactionKeys, parser.transactionKey(account, search))
	}
	return nil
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
				MatchedBy: s.matchedBy(line),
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

func (s *paymentMatchingService) bankResponse(ctx context.Context, line *bankline.BankTransaction) (*dto.BankTransactionResponse, error) {
	responses, err := s.bankResponses(ctx, []*bankline.BankTransaction{line})
	if err != nil {
		return nil, err
	}
	return responses[0], nil
}

// bankResponses builds the responses for lines: names, invoice numbers, the payments a confirmation wrote, whether it
// can be undone, and whether the line is still being classified.
func (s *paymentMatchingService) bankResponses(ctx context.Context, lines []*bankline.BankTransaction) ([]*dto.BankTransactionResponse, error) {
	if len(lines) == 0 {
		return []*dto.BankTransactionResponse{}, nil
	}
	confirmedIDs := lo.FilterMap(lines, func(l *bankline.BankTransaction, _ int) (string, bool) {
		return l.ID, l.ReconciliationStatus == types.BankTransactionStatusConfirmed
	})
	paymentsByLine, err := s.linePayments(ctx, confirmedIDs)
	if err != nil {
		return nil, err
	}
	blockers, err := s.undoBlockers(ctx, paymentsByLine, nil)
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
	var actorIDs []string
	for _, line := range lines {
		actorIDs = append(actorIDs, lo.FromPtr(line.ConfirmedBy))
		if line.ReconciliationStatus == types.BankTransactionStatusIgnored {
			actorIDs = append(actorIDs, line.UpdatedBy)
		}
	}
	actors, err := s.actorNames(ctx, lo.Uniq(lo.Compact(actorIDs)))
	if err != nil {
		return nil, err
	}
	processingFiles := lo.SliceToMap(s.PaymentReclassifier.processingFiles(ctx), func(sha string) (string, bool) { return sha, true })

	responses := make([]*dto.BankTransactionResponse, 0, len(lines))
	for _, line := range lines {
		resp := &dto.BankTransactionResponse{
			ID: line.ID, FileName: line.FileName, FileSHA256: line.FileSHA256,
			Amount: line.Amount, Currency: line.Currency, ValueDate: line.ValueDate,
			Narration: line.Narration, PayerName: line.PayerName, PayerAccount: line.PayerAccount, Source: line.Source,
			ReconciliationStatus: line.ReconciliationStatus,
			Processing:           line.IsPending() && line.Classification == nil && processingFiles[lo.FromPtr(line.FileSHA256)],
			Match:                s.matchResponse(line, names, numbers),
			Customer:             s.customerRef(line.CustomerID, names),
			Split:                s.splitResponse(line.Split, numbers),
			Payments:             make([]*dto.BankTransactionPaymentResponse, 0),
			ConfirmedBy:          line.ConfirmedBy, ConfirmedAt: line.ConfirmedAt,
			ConfirmedByName: lo.EmptyableToPtr(actors[lo.FromPtr(line.ConfirmedBy)]),
			DuplicateOf:     line.DuplicateOfID,
			CreatedAt:       line.CreatedAt, UpdatedAt: line.UpdatedAt,
		}
		if line.ReconciliationStatus == types.BankTransactionStatusIgnored {
			// An ignored line changes only when reopened, so its last update is the ignore (the audit log has every one).
			resp.Ignore = &dto.BankTransactionIgnoreResponse{
				Reason: lo.FromPtr(line.IgnoreReason), By: line.UpdatedBy, ByName: actors[line.UpdatedBy], At: lo.ToPtr(line.UpdatedAt),
			}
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

func (s *paymentMatchingService) matchResponse(line *bankline.BankTransaction, names, numbers map[string]string) *dto.PaymentMatchResponse {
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

// actorNames names who acted on lines: a user by name, else email (one read, scoped to the tenant); the auto-apply
// system actor by its label. Other ids get no name.
func (s *paymentMatchingService) actorNames(ctx context.Context, ids []string) (map[string]string, error) {
	result := map[string]string{}
	var userIDs []string
	for _, id := range ids {
		if id == types.ActorIDBankAutoApply {
			result[id] = "Bank auto-apply"
			continue
		}
		userIDs = append(userIDs, id)
	}
	if len(userIDs) == 0 {
		return result, nil
	}
	users, _, err := s.UserRepo.ListByFilter(ctx, &types.UserFilter{QueryFilter: types.NewNoLimitPublishedQueryFilter(), UserIDs: userIDs})
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		result[u.ID] = cmp.Or(u.Name, u.Email)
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

// matchedBy is who confirmed a bank line: SYSTEM when auto-apply did, USER when a person did; empty while not confirmed.
func (s *paymentMatchingService) matchedBy(line *dto.BankTransactionResponse) types.TransactionMatchedBy {
	switch {
	case line.ReconciliationStatus != types.BankTransactionStatusConfirmed:
		return ""
	case line.Match != nil && line.Match.Evidence != nil && line.Match.Evidence.AutoApplied:
		return types.TransactionMatchedBySystem
	default:
		return types.TransactionMatchedByUser
	}
}
