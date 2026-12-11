package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// autoApplyFailedReason is what a line auto-apply could not confirm says, for the person who reviews it.
const autoApplyFailedReason = "Auto-apply could not confirm this line; review it"

// autoApply confirms, as the system actor, the just-classified lines whose match is certain, in the given order.
// A line that no longer qualifies under its lock is skipped; a failure is noted on the line and never fails the run.
func (s *paymentMatchingService) autoApply(ctx context.Context, lineIDs []string) {
	if len(lineIDs) == 0 {
		return
	}
	cfg, err := service.BankTransactionAutoApply(ctx, s.ServiceParams)
	if err != nil {
		s.Logger.Error(ctx, "failed to read the bank transaction auto-apply setting", "error", err)
		return
	}
	if !cfg.Enabled {
		return
	}

	ctx = types.SetDerivedSystemActor(ctx, types.ActorIDBankAutoApply)
	ctx = types.SetUserID(ctx, types.ActorIDBankAutoApply)
	guard := func(ctx context.Context, line *bankline.BankTransaction) (bool, error) {
		return s.qualifiesForAutoApply(ctx, line, cfg.MinConfidence)
	}
	for _, id := range lineIDs {
		result, err := s.confirm(ctx, id, dto.ConfirmBankTransactionRequest{}, guard)
		if err != nil {
			s.Logger.Info(ctx, "auto-apply could not confirm a bank transaction; left for a person", "bank_transaction_id", id, "reason", err.Error())
			s.recordAutoApplyError(ctx, id)
			continue
		}
		if result == batchConfirmed {
			s.Logger.Info(ctx, "auto-applied a bank transaction", "bank_transaction_id", id)
		}
	}
}

// qualifiesForAutoApply reports a PENDING line no person chose for, suggested with enough confidence for a customer
// the rules found, whose split pays exactly what each of that customer's invoices still owes.
func (s *paymentMatchingService) qualifiesForAutoApply(ctx context.Context, line *bankline.BankTransaction, minConfidence decimal.Decimal) (bool, error) {
	if !line.IsPending() || line.HasPersonChoice() {
		return false, nil
	}
	evidence := line.Evidence()
	if evidence.Confidence == nil || evidence.Confidence.LessThan(minConfidence) {
		return false, nil
	}
	if lo.FromPtr(line.SuggestedCustomerID) == "" || evidence.CustomerSource == string(customerSourceAI) {
		return false, nil
	}
	if !s.splitIsInvoicesOnly(line) {
		return false, nil
	}

	invoices, err := s.splitInvoices(ctx, line.SuggestedSplit)
	if err != nil {
		return false, err
	}
	if !s.invoicesOweTheSplit(line, invoices) {
		return false, nil
	}
	return s.isAutoApplicable(line, invoices), nil
}

// isAutoApplicable reports a suggestion certain enough to confirm alone: EXACT_MATCH or MULTIPLE_INVOICES, or a
// LIKELY_MATCH whose customer is a learned alias that either fired the match or paid invoices its narration names.
func (s *paymentMatchingService) isAutoApplicable(line *bankline.BankTransaction, invoices []*invoice.Invoice) bool {
	evidence := line.Evidence()
	switch lo.FromPtr(line.Classification) {
	case types.MatchClassificationExactMatch, types.MatchClassificationMultipleInvoices:
		return true
	case types.MatchClassificationLikelyMatch:
		if evidence.CustomerSource != string(customerSourceAlias) {
			return false
		}
		switch evidence.RuleFired {
		case types.MatchRuleAlias:
			return true
		case types.MatchRuleReference:
			return s.narrationNames(line, invoices)
		}
	}
	return false
}

// narrationNames reports every invoice written, with its letters, in the line's own narration (not read by the AI).
func (s *paymentMatchingService) narrationNames(line *bankline.BankTransaction, invoices []*invoice.Invoice) bool {
	tokens := s.classifier.referenceTokens(lo.FromPtr(line.Narration))
	for _, inv := range invoices {
		if s.classifier.mentions(inv, tokens) != referenceWithLetters {
			return false
		}
	}
	return true
}

// splitIsInvoicesOnly reports a suggested split of invoice lines only, with no credit or write-off, adding up to the
// line's amount.
func (s *paymentMatchingService) splitIsInvoicesOnly(line *bankline.BankTransaction) bool {
	split := line.SuggestedSplit
	if split == nil || len(split.Lines) == 0 {
		return false
	}
	if !split.CreditAmount.IsZero() || !split.WrittenOffAmount.IsZero() {
		return false
	}

	total := decimal.Zero
	for _, l := range split.Lines {
		total = total.Add(l.Amount)
	}
	return total.Equal(line.Amount)
}

func (s *paymentMatchingService) splitInvoices(ctx context.Context, split *types.BankTransactionSplit) ([]*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = lo.Map(split.Lines, func(l types.BankTransactionSplitLine, _ int) string { return l.InvoiceID })
	filter.SkipLineItems = true
	return s.InvoiceRepo.List(ctx, filter)
}

// invoicesOweTheSplit reports every split invoice finalized, the suggested customer's, in the line's currency and
// still owing exactly its split amount.
func (s *paymentMatchingService) invoicesOweTheSplit(line *bankline.BankTransaction, invoices []*invoice.Invoice) bool {
	byID := lo.SliceToMap(invoices, func(inv *invoice.Invoice) (string, *invoice.Invoice) { return inv.ID, inv })
	for _, l := range line.SuggestedSplit.Lines {
		inv := byID[l.InvoiceID]
		if inv == nil || inv.InvoiceStatus != types.InvoiceStatusFinalized || isPurchasedCredit(inv) {
			return false
		}
		if inv.CustomerID != *line.SuggestedCustomerID || !types.IsMatchingCurrency(inv.Currency, line.Currency) {
			return false
		}
		if !inv.AmountRemaining.Equal(l.Amount) {
			return false
		}
	}
	return true
}

// recordAutoApplyError notes, on a line still PENDING, that auto-apply could not confirm it; nothing else changes.
func (s *paymentMatchingService) recordAutoApplyError(ctx context.Context, lineID string) {
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, lineID)
		if err != nil || !line.IsPending() {
			return err
		}
		evidence := *line.Evidence()
		evidence.AutoApplyError = autoApplyFailedReason
		line.MatchEvidence = &evidence
		return s.BankTransactionRepo.SaveSuggestion(txCtx, line)
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to note that auto-apply could not confirm a bank transaction", "error", err, "bank_transaction_id", lineID)
	}
}
