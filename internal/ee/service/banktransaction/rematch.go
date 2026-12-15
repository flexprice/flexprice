package banktransaction

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Rematch suggests invoices again, without the AI, for pending classified lines whose picked customer owns one of
// invoiceIDs. A failure for one customer or line is logged and the rest go on; the failures are returned joined so the
// activity retries, which is safe as each line is reread under its lock.
func (s *bankTransactionService) Rematch(ctx context.Context, invoiceIDs []string) error {
	if len(invoiceIDs) == 0 {
		return nil
	}
	invoices, err := s.InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), InvoiceIDs: invoiceIDs, SkipLineItems: true,
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, customerID := range lo.Uniq(lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.CustomerID })) {
		suggestedFor, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
			QueryFilter:            types.NewNoLimitQueryFilter(),
			ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
			SuggestedCustomerID:    customerID,
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to list bank lines to rematch", "error", err, "customer_id", customerID)
			errs = append(errs, err)
			continue
		}
		// The suggested customer counts only when classify picked it, as it then suggested a split over its invoices.
		var lines []*bankline.BankTransaction
		for _, l := range suggestedFor {
			suggestedCustomer := lo.FindOrElse(l.Suggestions, nil, func(sug *suggestion.Suggestion) bool { return sug.Type == types.SuggestionTypeCustomer })
			picked := suggestedCustomer.GetCustomer().GetBestCustomerID() == customerID &&
				l.Classification != types.MatchClassificationUnknownCustomer && l.Classification != types.MatchClassificationCustomerUnclear
			if l.ClassifiedAt != nil && picked {
				lines = append(lines, l)
			}
		}
		suggested := lo.SliceToMap(lines, func(l *bankline.BankTransaction) (string, *lineSuggestion) {
			return l.ID, &lineSuggestion{classification: l.Classification, customerID: customerID}
		})
		if err := s.suggestInvoices(ctx, lines, suggested); err != nil {
			s.Logger.Error(ctx, "failed to suggest invoices to rematch", "error", err, "customer_id", customerID)
			errs = append(errs, err)
			continue
		}

		now := clock.Now()
		for _, line := range lines {
			r := suggested[line.ID]
			if r.invoice == nil {
				continue
			}
			err := s.DB.WithTx(ctx, func(ctx context.Context) error {
				current, err := s.BankTransactionRepo.GetForUpdate(ctx, line.ID)
				if err != nil {
					return err
				}
				if !current.IsPending() || current.ClassifiedAt == nil {
					return nil
				}
				return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Classify(r.classification, now, r.invoice).Build())
			})
			if err != nil {
				s.Logger.Error(ctx, "failed to rematch bank line", "error", err, "bank_transaction_id", line.ID)
				errs = append(errs, err)
			}
		}
		s.Logger.Info(ctx, "bank lines rematched", "customer_id", customerID, "lines", len(lines))
	}
	return errors.Join(errs...)
}
