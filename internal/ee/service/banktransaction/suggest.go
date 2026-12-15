package banktransaction

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// BankTransactionSuggestionService suggests the customer and the split of pending bank lines.
type BankTransactionSuggestionService interface {
	// Classify suggests a customer and a split for each pending, unclassified line among lineIDs and saves them with
	// a classification. Lines a person already gave a customer or split, or that were classified meanwhile, are
	// skipped, so a retry is safe.
	Classify(ctx context.Context, lineIDs []string) error
}

type bankTransactionSuggestionService struct {
	service.ServiceParams
	customers suggestion.SuggestionService[*customersuggestion.CustomerRequest]
	invoices  suggestion.SuggestionService[*invoicesuggestion.InvoiceRequest]
}

func NewBankTransactionSuggestionService(
	params service.ServiceParams,
	customers suggestion.SuggestionService[*customersuggestion.CustomerRequest],
	invoices suggestion.SuggestionService[*invoicesuggestion.InvoiceRequest],
) BankTransactionSuggestionService {
	return &bankTransactionSuggestionService{ServiceParams: params, customers: customers, invoices: invoices}
}

// lineSuggestion is what Classify saves on one line.
type lineSuggestion struct {
	classification types.MatchClassification
	customerID     *string
	split          *types.BankTransactionSplit
}

func (s *bankTransactionSuggestionService) Classify(ctx context.Context, lineIDs []string) error {
	if len(lineIDs) == 0 {
		return nil
	}
	lines, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
		QueryFilter:            types.NewNoLimitQueryFilter(),
		IDs:                    lineIDs,
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
		Unclassified:           true,
	})
	if err != nil {
		return err
	}
	lines = lo.Filter(lines, func(line *bankline.BankTransaction, _ int) bool { return s.untouched(line) })
	if len(lines) == 0 {
		return nil
	}

	suggested, err := s.suggestCustomers(ctx, lines)
	if err != nil {
		return err
	}
	if err := s.suggestInvoices(ctx, lines, suggested); err != nil {
		return err
	}

	now := clock.Now()
	for _, line := range lines {
		r := suggested[line.ID]
		err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			current, err := s.BankTransactionRepo.GetForUpdate(ctx, line.ID)
			if err != nil {
				return err
			}
			if !current.IsPending() || current.ClassifiedAt != nil || !s.untouched(current) {
				return nil
			}
			return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Classify(r.classification, r.customerID, r.split, now).Build())
		})
		if err != nil {
			return err
		}
	}
	s.Logger.Info(ctx, "bank lines classified", "lines", len(lines))
	return nil
}

// suggestCustomers picks each line's customer: by a rule (a learned alias or an exact name), else by the AI when it
// is sure enough.
func (s *bankTransactionSuggestionService) suggestCustomers(ctx context.Context, lines []*bankline.BankTransaction) (map[string]*lineSuggestion, error) {
	out := map[string]*lineSuggestion{}
	asked := []*bankline.BankTransaction{}
	items := []*customersuggestion.CustomerQuery{}
	for _, line := range lines {
		out[line.ID] = &lineSuggestion{classification: types.MatchClassificationUnknownCustomer}
		if strings.TrimSpace(line.PayerName) == "" && strings.TrimSpace(line.Narration) == "" {
			continue
		}
		asked = append(asked, line)
		items = append(items, &customersuggestion.CustomerQuery{Name: line.PayerName, Narration: line.Narration, Amount: line.Amount})
	}
	if len(items) == 0 {
		return out, nil
	}

	suggested, err := s.customers.Suggest(ctx, &customersuggestion.CustomerRequest{
		Subject: types.SuggestionSubjectBankPayment,
		Items:   items,
	})
	if err != nil {
		return nil, err
	}
	for i, sug := range suggested {
		if i >= len(asked) {
			break
		}
		c, r := sug.GetCustomer(), out[asked[i].ID]
		if c == nil {
			continue
		}
		best := lo.FindOrElse(c.Candidates, nil, func(cand *suggestion.CustomerCandidate) bool { return cand.CustomerID == c.GetBestCustomerID() })
		switch {
		case best != nil && best.Evidence != nil && (best.Evidence.Source == types.SuggestionSourceRules || best.Evidence.Confidence >= s.Config.CustomerMatch.ExistingThreshold):
			r.customerID = lo.ToPtr(best.CustomerID)
		case len(c.Candidates) > 0:
			r.classification = types.MatchClassificationCustomerUnclear
		}
	}
	return out, nil
}

// suggestInvoices splits the payment of each line with a customer over that customer's open invoices.
func (s *bankTransactionSuggestionService) suggestInvoices(ctx context.Context, lines []*bankline.BankTransaction, suggested map[string]*lineSuggestion) error {
	invoicesOf := map[string][]*invoicesuggestion.InvoiceRecord{}
	paid := []*bankline.BankTransaction{}
	items := []*invoicesuggestion.InvoiceQuery{}
	for _, line := range lines {
		customerID := lo.FromPtr(suggested[line.ID].customerID)
		if customerID == "" {
			continue
		}
		if _, ok := invoicesOf[customerID]; !ok {
			open, err := s.openInvoices(ctx, customerID)
			if err != nil {
				return err
			}
			invoicesOf[customerID] = open
		}
		paid = append(paid, line)
		items = append(items, &invoicesuggestion.InvoiceQuery{
			Amount: line.Amount, Currency: line.Currency, Narration: line.Narration, Invoices: invoicesOf[customerID],
		})
	}
	if len(items) == 0 {
		return nil
	}

	splits, err := s.invoices.Suggest(ctx, &invoicesuggestion.InvoiceRequest{Items: items})
	if err != nil {
		return err
	}
	for i, sug := range splits {
		inv := sug.GetInvoice()
		if i >= len(paid) || inv == nil || inv.Evidence == nil {
			continue
		}
		r := suggested[paid[i].ID]
		r.classification, r.split = s.classify(inv, items[i].Invoices)
	}
	return nil
}

// classify names what the split does with the payment; a suggestion with no invoices saves no split.
func (s *bankTransactionSuggestionService) classify(sug *suggestion.InvoiceSuggestion, invoices []*invoicesuggestion.InvoiceRecord) (types.MatchClassification, *types.BankTransactionSplit) {
	signals := sug.Evidence.Signals
	if len(sug.Invoices) == 0 {
		switch {
		case lo.Contains(signals, invoicesuggestion.SignalCurrencyMismatch):
			return types.MatchClassificationCurrencyMismatch, nil
		case lo.Contains(signals, invoicesuggestion.SignalAmbiguous):
			return types.MatchClassificationAmbiguousMatch, nil
		default:
			return types.MatchClassificationNoMatchingInvoice, nil
		}
	}

	split := &types.BankTransactionSplit{UnappliedAmount: sug.UnappliedAmount}
	for _, c := range sug.Invoices {
		split.Lines = append(split.Lines, types.BankTransactionSplitLine{InvoiceID: c.InvoiceID, Amount: c.Amount})
	}
	remaining := lo.SliceToMap(invoices, func(inv *invoicesuggestion.InvoiceRecord) (string, decimal.Decimal) { return inv.ID, inv.Remaining })
	switch {
	case sug.UnappliedAmount.IsPositive():
		return types.MatchClassificationOverpayment, split
	case lo.SomeBy(sug.Invoices, func(c *suggestion.InvoiceCandidate) bool { return c.Amount.LessThan(remaining[c.InvoiceID]) }):
		return types.MatchClassificationPartialPayment, split
	case lo.Contains(signals, invoicesuggestion.SignalDigitsReference):
		return types.MatchClassificationLikelyMatch, split
	case len(sug.Invoices) == 1:
		return types.MatchClassificationExactMatch, split
	default:
		return types.MatchClassificationMultipleInvoices, split
	}
}

// openInvoices lists the customer's finalized invoices that still owe money, dated by when they fall due.
func (s *bankTransactionSuggestionService) openInvoices(ctx context.Context, customerID string) ([]*invoicesuggestion.InvoiceRecord, error) {
	invoices, err := s.InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter:       types.NewNoLimitQueryFilter(),
		CustomerID:        customerID,
		InvoiceStatus:     []types.InvoiceStatus{types.InvoiceStatusFinalized},
		AmountRemainingGt: lo.ToPtr(decimal.Zero),
		SkipLineItems:     true,
	})
	if err != nil {
		return nil, err
	}
	records := make([]*invoicesuggestion.InvoiceRecord, 0, len(invoices))
	for _, inv := range invoices {
		records = append(records, &invoicesuggestion.InvoiceRecord{
			ID:        inv.ID,
			Number:    lo.FromPtr(inv.InvoiceNumber),
			Remaining: inv.AmountRemaining,
			Currency:  inv.Currency,
			DueDate:   lo.FromPtrOr(inv.DueDate, lo.FromPtrOr(inv.FinalizedAt, inv.CreatedAt)),
		})
	}
	return records, nil
}

// untouched reports a line no person has given a customer or a split yet.
func (s *bankTransactionSuggestionService) untouched(line *bankline.BankTransaction) bool {
	return line.CustomerID == nil && line.Split == nil
}
