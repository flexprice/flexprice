package banktransaction

import (
	"cmp"
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

func (s *paymentMatchingService) ListTransactions(ctx context.Context, filter *types.TransactionFilter) (*dto.ListTransactionsResponse, error) {
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	filter.SplitLists()
	if err := filter.View.Validate(); err != nil {
		return nil, err
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	processing, err := s.processingFiles(ctx)
	if err != nil {
		return nil, err
	}
	filter.ProcessingFiles = processing
	if err := s.addSearchTransactionKeys(ctx, filter); err != nil {
		return nil, err
	}
	if err := s.addSearchMatches(ctx, filter); err != nil {
		return nil, err
	}

	lines, total, err := s.BankTransactionRepo.ListPage(ctx, filter)
	if err != nil {
		return nil, err
	}
	items, err := s.transactionResponses(ctx, lines, filter.ProcessingFiles)
	if err != nil {
		return nil, err
	}
	resp := &dto.ListTransactionsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}
	if filter.Include == types.TransactionListIncludeSummary {
		summary, err := s.BankTransactionRepo.Summary(ctx, filter)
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
	accounts, err := service.BankStatementAccounts(ctx, s.ServiceParams)
	if err != nil {
		return err
	}
	parser := &statementParser{}
	for account := range accounts.Accounts {
		filter.SearchTransactionKeys = append(filter.SearchTransactionKeys, parser.transactionKey(account, search))
	}
	return nil
}

// searchMatchLimit caps the customers and invoices one search resolves; a search that names more is too broad to
// narrow the grid by them.
const searchMatchLimit = 1000

// addSearchMatches resolves q into the readable customers named like it and the invoices numbered like it, through
// their own repositories, so the grid matches lines by them.
func (s *paymentMatchingService) addSearchMatches(ctx context.Context, filter *types.TransactionFilter) error {
	search := strings.TrimSpace(filter.Q)
	if search == "" {
		return nil
	}
	customerFilter := &types.CustomerFilter{QueryFilter: types.NewDefaultQueryFilter(), NameContains: search}
	customerFilter.Limit = lo.ToPtr(searchMatchLimit)
	customers, err := s.CustomerRepo.List(ctx, customerFilter)
	if err != nil {
		return err
	}
	for _, c := range customers {
		filter.SearchCustomerIDs = append(filter.SearchCustomerIDs, c.ID)
	}

	invoiceFilter := &types.InvoiceFilter{QueryFilter: types.NewDefaultQueryFilter(), InvoiceNumberContains: search, SkipLineItems: true}
	invoiceFilter.Limit = lo.ToPtr(searchMatchLimit)
	invoices, err := s.InvoiceRepo.List(ctx, invoiceFilter)
	if err != nil {
		return err
	}
	for _, inv := range invoices {
		filter.SearchInvoiceIDs = append(filter.SearchInvoiceIDs, inv.ID)
	}
	return nil
}

// transactionResponses builds the grid's rows from the page's lines, in the page's order.
func (s *paymentMatchingService) transactionResponses(ctx context.Context, lines []*bankline.BankTransaction, processing []string) ([]*dto.TransactionResponse, error) {
	responses, err := s.bankResponses(ctx, lines, processing)
	if err != nil {
		return nil, err
	}
	items := make([]*dto.TransactionResponse, 0, len(responses))
	for _, line := range responses {
		customer := line.Customer
		if customer == nil && line.Match != nil {
			customer = line.Match.SuggestedCustomer
		}
		items = append(items, &dto.TransactionResponse{Customer: customer, BankTransaction: line})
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
	processing, err := s.processingFiles(ctx)
	if err != nil {
		return nil, err
	}
	responses, err := s.bankResponses(ctx, []*bankline.BankTransaction{line}, processing)
	if err != nil {
		return nil, err
	}
	return responses[0], nil
}

// bankResponses builds the responses for lines: names, invoice numbers, the payments a confirmation wrote, whether it
// can be undone, and whether the line is still being classified (its file is among the processing files).
func (s *paymentMatchingService) bankResponses(ctx context.Context, lines []*bankline.BankTransaction, processing []string) ([]*dto.BankTransactionResponse, error) {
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
		if setAside(line) {
			actorIDs = append(actorIDs, line.UpdatedBy)
		}
	}
	actors, err := s.actorNames(ctx, lo.Uniq(lo.Compact(actorIDs)))
	if err != nil {
		return nil, err
	}
	processingFiles := lo.SliceToMap(processing, func(sha string) (string, bool) { return sha, true })

	responses := make([]*dto.BankTransactionResponse, 0, len(lines))
	for _, line := range lines {
		resp := s.lineResponse(line, names, numbers, actors, paymentsByLine[line.ID], processingFiles)
		if line.ReconciliationStatus == types.BankTransactionStatusConfirmed {
			resp.CanUndo, resp.UndoBlockedReason = blockers[line.ID] == "", lo.EmptyableToPtr(blockers[line.ID])
		}
		responses = append(responses, resp)
	}
	return responses, nil
}

// lineResponse is one line's response from the names, invoice numbers, actor names and payments read for it; a
// missing entry leaves its field empty.
func (s *paymentMatchingService) lineResponse(line *bankline.BankTransaction, names, numbers, actors map[string]string, payments []*payment.Payment, processingFiles map[string]bool) *dto.BankTransactionResponse {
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
	if setAside(line) {
		// An ignored or duplicate line changes only when reopened, so its last update is the one that set it aside (the
		// audit log has every one). A duplicate carries no reason.
		reason := lo.Ternary(line.ReconciliationStatus == types.BankTransactionStatusIgnored, lo.FromPtr(line.ReconciliationReason), "")
		resp.Ignore = &dto.BankTransactionIgnoreResponse{
			Reason: reason, By: line.UpdatedBy, ByName: actors[line.UpdatedBy], At: lo.ToPtr(line.UpdatedAt),
		}
	}
	for _, p := range payments {
		resp.Payments = append(resp.Payments, &dto.BankTransactionPaymentResponse{
			ID: p.ID, DestinationType: p.DestinationType, DestinationID: p.DestinationID, InvoiceNumber: numbers[p.DestinationID],
			Amount: p.Amount, Currency: p.Currency, PaymentStatus: p.PaymentStatus,
		})
	}
	return resp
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

// setAside reports a line a person ignored or marked a duplicate.
func setAside(line *bankline.BankTransaction) bool {
	return line.ReconciliationStatus == types.BankTransactionStatusIgnored || line.ReconciliationStatus == types.BankTransactionStatusDuplicate
}
