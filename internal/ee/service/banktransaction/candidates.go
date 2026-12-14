package banktransaction

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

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
	// Purchased credit is paid through its checkout, never from a bank line.
	if inv.InvoiceStatus != types.InvoiceStatusFinalized || !inv.AmountRemaining.IsPositive() || isPurchasedCredit(inv) {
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
		line    *bankline.BankTransaction
		score   int
		reasons []string
	}
	var matches []scored
	for _, line := range open {
		// A tax refund or bank interest is no customer's payment, whatever its amount.
		if lo.FromPtr(line.Classification) == types.MatchClassificationNotCustomerPayment || nonCustomerPattern.MatchString(lo.FromPtr(line.Narration)) {
			continue
		}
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

	processing, err := s.processingFiles(ctx)
	if err != nil {
		return nil, err
	}
	items, err := s.bankResponses(ctx, lo.Map(matches, func(m scored, _ int) *bankline.BankTransaction { return m.line }), processing)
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
