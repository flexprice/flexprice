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

// Rematch runs the invoice step again, without the AI, for each pending line already classified with a customer of
// invoiceIDs: the one a person chose, else the suggested one when it was picked. A finalized invoice can now be
// suggested; a voided one drops out of the suggestions. Lines with no customer, and those not classified yet, are left
// to classify.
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
		linked, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
			QueryFilter:            types.NewNoLimitQueryFilter(),
			ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
			LinkedCustomerID:       customerID,
		})
		if err != nil {
			return err
		}
		// The suggested customer counts only when classify picked it, as it then suggested a split over its invoices.
		var lines []*bankline.BankTransaction
		for _, l := range linked {
			suggestedCustomer := lo.FindOrElse(l.Suggestions, nil, func(sug *suggestion.Suggestion) bool { return sug.Type == types.SuggestionTypeCustomer })
			picked := suggestedCustomer.GetCustomer().GetBestCustomerID() == customerID &&
				l.Classification != types.MatchClassificationUnknownCustomer && l.Classification != types.MatchClassificationCustomerUnclear
			switch {
			case l.ClassifiedAt == nil:
			case l.CustomerID != nil && *l.CustomerID == customerID, l.CustomerID == nil && picked:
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
				// A person may have chosen another customer meanwhile.
				if !current.IsPending() || current.ClassifiedAt == nil || lo.FromPtr(current.CustomerID) != lo.FromPtr(line.CustomerID) {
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
