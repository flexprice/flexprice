package banktransaction

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// lineSuggestion is what classify saves on one line. customerID is the picked customer, or the top guess on a
// customer_unclear line, whose invoices the split is suggested over.
type lineSuggestion struct {
	classification types.MatchClassification
	customerID     string
	customer       *suggestiondomain.Suggestion
	invoice        *suggestiondomain.Suggestion
}

// classify suggests a customer and a split for each pending, unclassified line among lineIDs and saves them as the
// line's suggestions, with a classification. It never sets the line's customer or split: a person confirms those.
// Lines classified meanwhile are skipped, so a retry is safe.
func (s *bankTransactionService) classify(ctx context.Context, lineIDs []string) error {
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
			if !current.IsPending() || current.ClassifiedAt != nil {
				return nil
			}
			return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Classify(r.classification, now, r.customer, r.invoice).Build())
		})
		if err != nil {
			return err
		}
	}
	s.Logger.Info(ctx, "bank lines classified", "lines", len(lines))
	return nil
}

func (s *bankTransactionService) RetryMatching(ctx context.Context, fileSHA256 string, allPending bool) (int, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return 0, err
	}
	filter := &types.BankTransactionFilter{
		QueryFilter:            types.NewNoLimitQueryFilter(),
		FileSHA256:             []string{fileSHA256},
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
	}
	if !allPending {
		filter.Classifications = []types.MatchClassification{types.MatchClassificationSuggestionFailed}
	}
	// Only a classified line no person has touched goes back to matching; the same test runs again on the locked row.
	resettable := func(line *bankline.BankTransaction) bool {
		return line.IsPending() && line.ClassifiedAt != nil && line.CustomerID == nil && line.Split == nil &&
			(allPending || line.Classification == types.MatchClassificationSuggestionFailed)
	}
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return 0, err
	}
	lines = lo.Filter(lines, func(line *bankline.BankTransaction, _ int) bool { return resettable(line) })
	if len(lines) == 0 {
		progress, err := s.ImportProgress(ctx, fileSHA256)
		if err != nil {
			return 0, err
		}
		// Lines still unclassified have nothing to reset, yet may have no run either, such as when the import could
		// not start one; a new run lists them.
		if progress.Classified < progress.Total {
			if err := s.startClassification(ctx, fileSHA256); err != nil {
				return 0, ierr.WithError(err).
					WithHint("Matching could not be started. Try again in a moment.").
					Mark(ierr.ErrServiceUnavailable)
			}
			return 0, nil
		}
		hint := "No line of this statement file failed matching, so there is nothing to retry."
		if allPending {
			hint = "Every line of this statement was already handled by a person, so there is nothing to match again."
		}
		return 0, ierr.NewErrorf("nothing to match again in statement file %s", fileSHA256).
			WithHint(hint).
			WithReportableDetails(map[string]any{"file_sha256": fileSHA256, "all_pending": allPending}).
			Mark(ierr.ErrValidation)
	}

	now := clock.Now()
	var reset []*bankline.BankTransaction
	for _, line := range lines {
		err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			current, err := s.BankTransactionRepo.GetForUpdate(ctx, line.ID)
			if err != nil || !resettable(current) {
				return err
			}
			reset = append(reset, current)
			return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Unclassify(now).Build())
		})
		if err != nil {
			return len(reset), err
		}
	}
	// The lines are reset before the run starts, since a run lists its lines when it begins. A run that cannot start
	// would leave them waiting forever, so each goes back to what it was, unless something wrote it since.
	if err := s.startClassification(ctx, fileSHA256); err != nil {
		// A request cancelled now must not leave the lines reset, so the restore outlives it.
		s.restoreLines(context.WithoutCancel(ctx), reset)
		return 0, ierr.WithError(err).
			WithHint("Matching could not be started. Try again in a moment.").
			Mark(ierr.ErrServiceUnavailable)
	}
	return len(reset), nil
}

// restoreLines puts lines a retry reset back to what they were before it, each under its lock, unless something
// classified or a person edited the line since.
func (s *bankTransactionService) restoreLines(ctx context.Context, lines []*bankline.BankTransaction) {
	for _, before := range lines {
		err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			current, err := s.BankTransactionRepo.GetForUpdate(ctx, before.ID)
			if err != nil || !current.IsPending() || current.ClassifiedAt != nil || current.CustomerID != nil || current.Split != nil {
				return err
			}
			return s.BankTransactionRepo.Update(ctx, before)
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to restore a line after matching could not start", "error", err, "bank_transaction_id", before.ID)
		}
	}
}

func (s *bankTransactionService) MarkSuggestionFailed(ctx context.Context, fileSHA256 string) error {
	lines, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
		QueryFilter:            types.NewNoLimitQueryFilter(),
		FileSHA256:             []string{fileSHA256},
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
		Unclassified:           true,
	})
	if err != nil {
		return err
	}
	now := clock.Now()
	for _, line := range lines {
		err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			current, err := s.BankTransactionRepo.GetForUpdate(ctx, line.ID)
			if err != nil {
				return err
			}
			// A line classified or decided since it was listed keeps what it has.
			if !current.IsPending() || current.ClassifiedAt != nil {
				return nil
			}
			return s.BankTransactionRepo.Update(ctx, bankline.NewBuilder(current).Classify(types.MatchClassificationSuggestionFailed, now).Build())
		})
		if err != nil {
			return err
		}
	}
	s.Logger.Info(ctx, "bank lines left for a person after suggestions failed", "file_sha256", fileSHA256, "lines", len(lines))
	return nil
}

// suggestCustomers picks each line's customer: by a rule (a learned alias or an exact name), else by the AI when it
// is sure enough. Below that, the AI's top candidate is kept as a guess: the line is customer_unclear, and the split
// is still suggested over the guess's invoices.
func (s *bankTransactionService) suggestCustomers(ctx context.Context, lines []*bankline.BankTransaction) (map[string]*lineSuggestion, error) {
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
	// A narration may carry the tenant's own name, as the payee; it is never read as a customer.
	tenant, err := s.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}

	suggested, err := s.customers.Suggest(ctx, &customersuggestion.CustomerRequest{
		Subject: types.SuggestionSubjectBankPayment,
		Items:   items,
		Payee:   tenant.Name,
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
		r.customer = sug
		best := lo.FindOrElse(c.Candidates, nil, func(cand *suggestiondomain.CustomerCandidate) bool { return cand.CustomerID == c.GetBestCustomerID() })
		switch {
		case best != nil && best.Evidence != nil && (best.Evidence.Source == types.SuggestionSourceRules || best.Evidence.Confidence >= s.Config.CustomerMatch.ExistingThreshold):
			r.customerID = best.CustomerID
		case best != nil:
			r.customerID = best.CustomerID
			r.classification = types.MatchClassificationCustomerUnclear
		case len(c.Candidates) > 0:
			r.classification = types.MatchClassificationCustomerUnclear
		}
	}
	return out, nil
}

// suggestInvoices splits the payment of each line with a customer over that customer's open invoices.
func (s *bankTransactionService) suggestInvoices(ctx context.Context, lines []*bankline.BankTransaction, suggested map[string]*lineSuggestion) error {
	invoicesOf := map[string][]*invoicesuggestion.InvoiceRecord{}
	paid := []*bankline.BankTransaction{}
	items := []*invoicesuggestion.InvoiceQuery{}
	for _, line := range lines {
		customerID := suggested[line.ID].customerID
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
		// On a guessed customer the classification stays customer_unclear: who paid is still for a person to say.
		if r.classification != types.MatchClassificationCustomerUnclear {
			r.classification = s.classification(inv, items[i].Invoices)
		}
		r.invoice = sug
	}
	return nil
}

// classification names what the suggested split does with the payment.
func (s *bankTransactionService) classification(sug *suggestiondomain.InvoiceSuggestion, invoices []*invoicesuggestion.InvoiceRecord) types.MatchClassification {
	signals := sug.Evidence.Signals
	// An ambiguous suggestion names the most overdue of several equal fits; a person still picks.
	if lo.Contains(signals, invoicesuggestion.SignalAmbiguous) {
		return types.MatchClassificationAmbiguousMatch
	}
	if len(sug.Invoices) == 0 {
		if lo.Contains(signals, invoicesuggestion.SignalCurrencyMismatch) {
			return types.MatchClassificationCurrencyMismatch
		}
		return types.MatchClassificationNoMatchingInvoice
	}

	remaining := lo.SliceToMap(invoices, func(inv *invoicesuggestion.InvoiceRecord) (string, decimal.Decimal) { return inv.ID, inv.Remaining })
	switch {
	case sug.UnappliedAmount.IsPositive():
		return types.MatchClassificationOverpayment
	case lo.SomeBy(sug.Invoices, func(c *suggestiondomain.InvoiceCandidate) bool { return c.Amount.LessThan(remaining[c.InvoiceID]) }):
		return types.MatchClassificationPartialPayment
	case lo.Contains(signals, invoicesuggestion.SignalDigitsReference):
		return types.MatchClassificationLikelyMatch
	case len(sug.Invoices) == 1:
		return types.MatchClassificationExactMatch
	default:
		return types.MatchClassificationMultipleInvoices
	}
}

// openInvoices lists the customer's finalized invoices that still owe money, dated by when they fall due.
func (s *bankTransactionService) openInvoices(ctx context.Context, customerID string) ([]*invoicesuggestion.InvoiceRecord, error) {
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
