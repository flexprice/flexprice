package banktransaction

import (
	"context"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/alias"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Confirm holds the line, then each invoice in id order, and pays every invoice from the line through the payment
// service: an OFFLINE payment, processed, so it succeeds and is applied to the invoice in this transaction. What the
// split leaves stays on the line as unapplied. Confirming again with the same choice returns the line.
func (s *bankTransactionService) Confirm(ctx context.Context, id, customerID string, lines []bankline.Line) (*bankline.BankTransaction, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if customerID == "" || len(lines) == 0 {
		return nil, ierr.NewError("customer and at least one invoice are required").
			WithHint("Choose the customer and the invoices this payment pays").
			Mark(ierr.ErrValidation)
	}
	var out *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if s.sameConfirmation(line, customerID, lines) {
			out = line
			return nil
		}
		if !line.IsPending() {
			return ierr.NewErrorf("bank transaction is %s", line.ReconciliationStatus).
				WithHint("Only a pending bank transaction can be confirmed").
				WithReportableDetails(map[string]any{"bank_transaction_id": id, "status": line.ReconciliationStatus}).
				Mark(ierr.ErrVersionConflict)
		}
		paid := decimal.Zero
		for _, l := range lines {
			paid = paid.Add(l.Amount)
		}
		placed := bankline.NewSplit(append([]bankline.Line{}, lines...), line.Amount.Sub(paid))
		if err := placed.Validate(line.Amount, line.Currency); err != nil {
			return err
		}
		cust, err := s.CustomerRepo.Get(ctx, customerID)
		if err != nil {
			return err
		}
		placed.CustomerName = cust.Name

		byInvoice := append([]bankline.Line{}, lines...)
		sort.Slice(byInvoice, func(i, j int) bool { return byInvoice[i].InvoiceID < byInvoice[j].InvoiceID })
		// Every invoice is locked and checked before any is paid, so a bad later line never rolls back a payment whose
		// provider sync has already started; after the checks only a database error can roll the confirm back.
		invoices := make([]*invoice.Invoice, len(byInvoice))
		for i, l := range byInvoice {
			if invoices[i], err = s.checkInvoice(ctx, line, customerID, l); err != nil {
				return err
			}
		}
		numbers := lo.SliceToMap(invoices, func(inv *invoice.Invoice) (string, string) { return inv.ID, lo.FromPtr(inv.InvoiceNumber) })
		for i := range placed.Lines {
			placed.Lines[i].InvoiceNumber = numbers[placed.Lines[i].InvoiceID]
		}
		payments := service.NewPaymentService(s.ServiceParams)
		for i, l := range byInvoice {
			if err := s.payInvoice(ctx, payments, line, invoices[i], l); err != nil {
				return err
			}
		}
		out = bankline.NewBuilder(line).Confirm(customerID, placed, types.GetUserID(ctx), clock.Now()).Build()
		return s.BankTransactionRepo.Update(ctx, out)
	})
	if err != nil {
		return nil, err
	}

	s.learnPayer(ctx, out, customerID)
	return out, nil
}

// learnPayer points the payer's name at the customer, so the next line from it is suggested for them: the full name,
// tried first, and the name less its rail prefixes, so the payer on another rail is known too. The shorter key is
// skipped when it already names someone else: an alias, or a customer's own name ("factory" of "CARD FACTORY LTD").
// Keys already learned are not written again. Failures are logged; the line stays confirmed.
func (s *bankTransactionService) learnPayer(ctx context.Context, line *bankline.BankTransaction, customerID string) {
	full := customersuggestion.NormalizeName(line.PayerName)
	if full == "" {
		return
	}
	keys := lo.Uniq([]string{full, customersuggestion.AliasKey(line.PayerName, types.SuggestionSubjectBankPayment)})
	known, err := s.AliasRepo.Find(ctx, types.AliasEntityTypeCustomer, keys)
	if err != nil {
		s.Logger.Error(ctx, "failed to learn the payer alias", "error", err, "bank_transaction_id", line.ID)
		return
	}

	for _, key := range keys {
		if known[key] == customerID {
			continue
		}
		if key != full && (known[key] != "" || s.namesAnotherCustomer(ctx, key, customerID)) {
			continue
		}
		err := s.AliasRepo.Create(ctx, &alias.Alias{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS),
			EntityID:        customerID,
			EntityType:      types.AliasEntityTypeCustomer,
			ValueNormalized: key,
			SourceType:      types.AliasSourceBankTransaction,
			SourceID:        line.ID,
			EnvironmentID:   types.GetEnvironmentID(ctx),
			BaseModel:       types.GetDefaultBaseModel(ctx),
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to learn the payer alias", "error", err, "bank_transaction_id", line.ID)
		}
	}
}

// namesAnotherCustomer reports a published customer other than customerID whose normalized name is key, or a search
// too full to tell; a failed search counts as yes.
func (s *bankTransactionService) namesAnotherCustomer(ctx context.Context, key, customerID string) bool {
	const limit = 50
	longest := lo.MaxBy(strings.Fields(key), func(a, b string) bool { return len(a) > len(b) })
	q := types.NewDefaultQueryFilter()
	q.Limit = lo.ToPtr(limit)
	q.Status = lo.ToPtr(types.StatusPublished)
	rows, err := s.CustomerRepo.List(ctx, &types.CustomerFilter{QueryFilter: q, NameContainsAny: []string{longest}})
	if err != nil {
		s.Logger.Error(ctx, "failed to check the payer alias", "error", err, "customer_id", customerID)
		return true
	}
	if len(rows) == limit {
		return true
	}
	return lo.SomeBy(rows, func(c *customer.Customer) bool {
		return c.ID != customerID && customersuggestion.NormalizeName(c.Name) == key
	})
}

// sameConfirmation reports a confirmed line already holding this customer and these invoice amounts.
func (s *bankTransactionService) sameConfirmation(line *bankline.BankTransaction, customerID string, lines []bankline.Line) bool {
	if line.ReconciliationStatus != types.BankTransactionStatusConfirmed || lo.FromPtr(line.CustomerID) != customerID ||
		line.Split == nil || len(line.Split.Lines) != len(lines) {
		return false
	}
	chosen := lo.SliceToMap(line.Split.Lines, func(l bankline.Line) (string, decimal.Decimal) { return l.InvoiceID, l.Amount })
	for _, l := range lines {
		if amount, ok := chosen[l.InvoiceID]; !ok || !amount.Equal(l.Amount) {
			return false
		}
		// Each stored invoice matches once, so naming one invoice twice is another choice.
		delete(chosen, l.InvoiceID)
	}
	return true
}

// checkInvoice locks the invoice and checks it can take l from the line.
func (s *bankTransactionService) checkInvoice(ctx context.Context, line *bankline.BankTransaction, customerID string, l bankline.Line) (*invoice.Invoice, error) {
	// The payment processor takes the same lock; holding it first keeps the remaining amount checked here true.
	if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: "invoice:" + l.InvoiceID}); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to lock the invoice").Mark(ierr.ErrInternal)
	}
	inv, err := s.InvoiceRepo.Get(ctx, l.InvoiceID)
	if err != nil {
		return nil, err
	}
	switch {
	case inv.CustomerID != customerID:
		return nil, ierr.NewErrorf("invoice %s belongs to another customer", inv.ID).
			WithHint("Choose invoices of the chosen customer").Mark(ierr.ErrValidation)
	case !strings.EqualFold(inv.Currency, line.Currency):
		return nil, ierr.NewErrorf("invoice %s is in %s, the payment is in %s", inv.ID, inv.Currency, line.Currency).
			WithHint("Choose invoices in the payment's currency").Mark(ierr.ErrValidation)
	case inv.InvoiceStatus != types.InvoiceStatusFinalized:
		return nil, ierr.NewErrorf("invoice %s is %s", inv.ID, inv.InvoiceStatus).
			WithHint("Only a finalized invoice can be paid").Mark(ierr.ErrValidation)
	case l.Amount.GreaterThan(inv.AmountRemaining):
		return nil, ierr.NewErrorf("invoice %s has %s left to pay, the split gives it %s", inv.ID, inv.AmountRemaining, l.Amount).
			WithHint("Pay an invoice at most what is left on it").Mark(ierr.ErrValidation)
	}
	return inv, nil
}

// payInvoice records the payment of l from the line to the checked invoice, and checks it was applied to it.
func (s *bankTransactionService) payInvoice(ctx context.Context, payments service.PaymentService, line *bankline.BankTransaction, inv *invoice.Invoice, l bankline.Line) error {
	remaining := inv.AmountRemaining
	p, err := payments.CreatePayment(ctx, &dto.CreatePaymentRequest{
		IdempotencyKey: idempotency.NewGenerator().GenerateKey(idempotency.ScopePayment, map[string]interface{}{
			"bank_transaction_id": line.ID, "invoice_id": inv.ID,
		}),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            l.Amount,
		Currency:          line.Currency,
		ProcessPayment:    true,
		BankTransactionID: lo.ToPtr(line.ID),
	})
	if err != nil {
		return err
	}
	if p.PaymentStatus != types.PaymentStatusSucceeded {
		return ierr.NewErrorf("payment for invoice %s is %s", inv.ID, p.PaymentStatus).
			WithHint("The payment could not be recorded; try again").Mark(ierr.ErrInternal)
	}
	// The processor applies a succeeded payment to the invoice but only logs a failure to; the confirm checks it did.
	paid, err := s.InvoiceRepo.Get(ctx, inv.ID)
	if err != nil {
		return err
	}
	if !paid.AmountRemaining.Equal(remaining.Sub(l.Amount)) {
		return ierr.NewErrorf("payment for invoice %s was not applied to it", inv.ID).
			WithHint("The payment could not be applied to the invoice; try again").
			WithReportableDetails(map[string]any{"invoice_id": inv.ID, "amount_remaining": paid.AmountRemaining}).
			Mark(ierr.ErrInternal)
	}
	return nil
}
