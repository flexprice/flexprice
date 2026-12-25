package banktransaction

import (
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const rematchPageSize = 500

// Rematch suggests invoices again, without the AI, for every eligible classified pending bank line in the environment,
// grouped by picked customer. A failure for one customer or line is logged and the rest go on; the failures are
// returned joined so the activity retries safely. It returns true when any invoice in the environment changed at or
// after the pass started, signalling the workflow to run a follow-up pass.
func (s *bankTransactionService) Rematch(ctx context.Context) (bool, error) {
	startedAt := clock.Now()
	linesByCustomer, err := s.listRematchableByCustomer(ctx)
	if err != nil {
		return false, err
	}
	if len(linesByCustomer) == 0 {
		return false, nil
	}

	customerIDs := make([]string, 0, len(linesByCustomer))
	for customerID := range linesByCustomer {
		customerIDs = append(customerIDs, customerID)
	}
	sort.Strings(customerIDs)

	var errs []error
	totalLines, totalUpdated := 0, 0
	for _, customerID := range customerIDs {
		lines := linesByCustomer[customerID]
		totalLines += len(lines)
		updated, err := s.rematchCustomer(ctx, customerID, lines)
		totalUpdated += updated
		if err != nil {
			errs = append(errs, err)
		}
	}

	changedFilter := types.NewDefaultQueryFilter()
	changedFilter.Limit = lo.ToPtr(1)
	changed, err := s.InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter:   changedFilter,
		UpdatedAtGTE:  &startedAt,
		SkipLineItems: true,
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to check for invoices updated during rematch", "error", err)
		errs = append(errs, err)
	}
	moreWork := len(changed) > 0
	s.Logger.Info(ctx, "bank lines rematched",
		"customers", len(customerIDs),
		"lines", totalLines,
		"updated", totalUpdated,
		"more_work", moreWork,
	)
	return moreWork, errors.Join(errs...)
}

func (s *bankTransactionService) listRematchableByCustomer(ctx context.Context) (map[string][]*bankline.BankTransaction, error) {
	linesByCustomer := map[string][]*bankline.BankTransaction{}
	seen := map[string]bool{}
	for offset := 0; ; offset += rematchPageSize {
		queryFilter := types.NewDefaultQueryFilter()
		queryFilter.Limit = lo.ToPtr(rematchPageSize)
		queryFilter.Offset = lo.ToPtr(offset)
		page, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
			QueryFilter:            queryFilter,
			ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
		})
		if err != nil {
			return nil, err
		}
		for _, line := range page {
			if seen[line.ID] {
				continue
			}
			seen[line.ID] = true
			customerID := rematchCustomerID(line)
			if customerID == "" {
				continue
			}
			linesByCustomer[customerID] = append(linesByCustomer[customerID], line)
		}
		if len(page) < rematchPageSize {
			break
		}
	}
	return linesByCustomer, nil
}

func (s *bankTransactionService) rematchCustomer(ctx context.Context, customerID string, lines []*bankline.BankTransaction) (int, error) {
	open, err := s.openInvoices(ctx, customerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to load open invoices to rematch", "error", err, "customer_id", customerID)
		return 0, err
	}

	var errs []error
	updated := 0
	for _, batch := range lo.Chunk(lines, classifyBatchSize) {
		n, err := s.rematchCustomerBatch(ctx, customerID, batch, open)
		updated += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return updated, errors.Join(errs...)
}

func (s *bankTransactionService) rematchCustomerBatch(
	ctx context.Context,
	customerID string,
	batch []*bankline.BankTransaction,
	open []*invoicesuggestion.InvoiceRecord,
) (int, error) {
	items := make([]*invoicesuggestion.InvoiceQuery, len(batch))
	for i, line := range batch {
		items[i] = &invoicesuggestion.InvoiceQuery{
			Amount:    line.Amount,
			Currency:  line.Currency,
			Narration: line.Narration,
			Invoices:  open,
		}
	}
	splits, err := s.invoices.Suggest(ctx, &invoicesuggestion.InvoiceRequest{Items: items})
	if err != nil {
		s.Logger.Error(ctx, "failed to suggest invoices to rematch", "error", err, "customer_id", customerID)
		return 0, err
	}

	now := clock.Now()
	var errs []error
	updated := 0
	for i, sug := range splits {
		if i >= len(batch) {
			break
		}
		inv := sug.GetInvoice()
		if inv == nil || inv.Evidence == nil {
			continue
		}
		line := batch[i]
		nextClassification := s.classification(inv, open)
		if line.Classification == nextClassification && sameInvoiceSuggestion(invoiceSuggestionOf(line), inv) {
			continue
		}

		wrote := false
		err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			current, err := s.BankTransactionRepo.GetForUpdate(ctx, line.ID)
			if err != nil {
				return err
			}
			if rematchCustomerID(current) != customerID {
				return nil
			}
			if current.Classification == nextClassification && sameInvoiceSuggestion(invoiceSuggestionOf(current), inv) {
				return nil
			}
			wrote = true
			return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Classify(nextClassification, now, sug).Build())
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to rematch bank line", "error", err, "bank_transaction_id", line.ID)
			errs = append(errs, err)
			continue
		}
		if wrote {
			updated++
		}
	}
	return updated, errors.Join(errs...)
}

// rematchCustomerID returns the picked customer whose invoices can be rematched for line, or "" when the line is not
// eligible for invoice-only rematch.
func rematchCustomerID(line *bankline.BankTransaction) string {
	if !line.IsPending() || line.ClassifiedAt == nil || !line.Classification.IsInvoiceRematchable() {
		return ""
	}
	for _, sug := range line.Suggestions {
		if sug != nil && sug.Type == types.SuggestionTypeCustomer {
			return sug.GetCustomer().GetBestCustomerID()
		}
	}
	return ""
}

func invoiceSuggestionOf(line *bankline.BankTransaction) *suggestiondomain.InvoiceSuggestion {
	for _, sug := range line.Suggestions {
		if sug != nil && sug.Type == types.SuggestionTypeInvoice {
			return sug.GetInvoice()
		}
	}
	return nil
}

func sameInvoiceSuggestion(a, b *suggestiondomain.InvoiceSuggestion) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !a.UnappliedAmount.Equal(b.UnappliedAmount) || len(a.Invoices) != len(b.Invoices) {
		return false
	}
	for i := range a.Invoices {
		ca, cb := a.Invoices[i], b.Invoices[i]
		if ca == nil || cb == nil {
			if ca != cb {
				return false
			}
			continue
		}
		if ca.InvoiceID != cb.InvoiceID || ca.InvoiceNumber != cb.InvoiceNumber || !ca.Amount.Equal(cb.Amount) {
			return false
		}
	}
	return sameSuggestionEvidence(a.Evidence, b.Evidence)
}

func sameSuggestionEvidence(a, b *suggestiondomain.SuggestionEvidence) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Source == b.Source &&
		a.Model == b.Model &&
		a.Steps == b.Steps &&
		a.Confidence == b.Confidence &&
		a.Reason == b.Reason &&
		slices.Equal(a.Signals, b.Signals)
}
