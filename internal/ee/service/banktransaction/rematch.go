package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Rematch runs the invoice step again, without the AI, for each pending line classified with a customer of invoiceIDs
// as its picked suggestion. A finalized invoice can now be suggested; a voided one drops out of the suggestions. A
// pending line has no chosen customer (that is set at confirm), and lines not classified yet are left to classify.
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
	for _, customerID := range lo.Uniq(lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.CustomerID })) {
		suggestedFor, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
			QueryFilter:            types.NewNoLimitQueryFilter(),
			ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
			SuggestedCustomerID:    customerID,
		})
		if err != nil {
			return err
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
			return err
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
				return err
			}
		}
		s.Logger.Info(ctx, "bank lines rematched", "customer_id", customerID, "lines", len(lines))
	}
	return nil
}
