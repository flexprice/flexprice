package service

import (
	"context"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Confirm writes a PENDING line's money where its split says, in one transaction: one SUCCEEDED payment per invoice,
// applied through the invoice payment path gateways use; a payment into the customer's wallet with a wallet credit for
// money kept as credit. A written-off amount stays on the line. Confirming a CONFIRMED line again with the same choice
// returns it as it is; a different customer or split is a 409. Locks are taken in one order everywhere: the line, its
// invoices by id, then the wallet.
func (s *paymentMatchingService) Confirm(ctx context.Context, id string, req dto.ConfirmBankTransactionRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var confirmed *banktransaction.BankTransaction
	var paymentIDs []string
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if line.ReconciliationStatus == types.BankTransactionStatusConfirmed {
			return s.sameConfirmation(line, req)
		}
		if !line.IsPending() {
			return s.notPending(line, "confirmed")
		}

		customerID := line.ChosenCustomerID()
		if req.CustomerID != nil {
			customerID = strings.TrimSpace(*req.CustomerID)
		}
		split := lo.Ternary(req.Split != nil, req.Split, line.ChosenSplit())
		if split == nil {
			return ierr.NewError("nothing to confirm yet").
				WithHint("Choose the customer and where the money goes: invoices, credit or a write-off").
				Mark(ierr.ErrValidation)
		}
		if _, err := s.checkSplit(txCtx, line, customerID, split); err != nil {
			return err
		}

		// Every payment of one confirmation shares a token, so a confirmation after an undo writes fresh keys.
		token := types.GenerateUUID()
		for _, l := range s.byInvoiceID(split.Lines) {
			p, err := s.payInvoice(txCtx, line, customerID, l, token)
			if err != nil {
				return err
			}
			paymentIDs = append(paymentIDs, p.ID)
		}
		if split.CreditAmount.IsPositive() {
			p, err := s.payWallet(txCtx, line, customerID, split.CreditAmount, token)
			if err != nil {
				return err
			}
			paymentIDs = append(paymentIDs, p.ID)
		}

		now := clock.Now()
		line.ReconciliationStatus = types.BankTransactionStatusConfirmed
		line.CustomerID, line.Split = lo.EmptyableToPtr(customerID), split
		line.ConfirmedBy, line.ConfirmedAt = lo.EmptyableToPtr(types.GetUserID(txCtx)), &now
		line.UpdatedAt = now
		confirmed = line
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionConfirmed), line)
	})
	if err != nil {
		return nil, err
	}
	for _, paymentID := range paymentIDs {
		postPaymentJournal(ctx, s.ServiceParams, paymentID)
	}
	if confirmed != nil {
		s.learnPayer(ctx, confirmed, lo.FromPtr(confirmed.CustomerID))
	}
	return s.GetBankTransaction(ctx, id)
}

// payInvoice writes one split line: a SUCCEEDED payment for the invoice, applied under the invoice lock.
func (s *paymentMatchingService) payInvoice(ctx context.Context, line *banktransaction.BankTransaction, customerID string, l types.BankTransactionSplitLine, token string) (*payment.Payment, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, l.InvoiceID)
	if err != nil {
		return nil, err
	}
	// Re-checked under the lock: the invoice may have been paid since the split was saved.
	if err := s.checkSplitInvoice(inv, l, customerID, line.Currency); err != nil {
		return nil, err
	}
	invoices := NewInvoiceService(s.ServiceParams).(*invoiceService)
	gated, _, err := invoices.isInvoiceGatedOnCheckout(ctx, inv, "")
	if err != nil {
		return nil, err
	}
	if gated != nil {
		return nil, errInvoiceCheckoutGated(inv.ID, "pay")
	}
	p := s.linePayment(ctx, line, types.PaymentDestinationTypeInvoice, inv.ID, l.Amount, token+":"+inv.ID)
	if err := s.PaymentRepo.Create(ctx, p); err != nil {
		return nil, err
	}
	if err := invoices.ReconcilePaymentStatus(ctx, inv.ID, s.invoiceStatusAfter(inv, l.Amount), &l.Amount); err != nil {
		return nil, err
	}
	// The money arrived on the line's value date, so an invoice it settles was paid then, not when it was confirmed.
	if inv.PaidAt == nil {
		paid, err := s.InvoiceRepo.Get(ctx, inv.ID)
		if err != nil {
			return nil, err
		}
		if paid.PaidAt != nil {
			paid.PaidAt = lo.ToPtr(line.ValueDate)
			if err := s.InvoiceRepo.Update(ctx, paid); err != nil {
				return nil, err
			}
		}
	}
	return p, nil
}

// payWallet keeps money as the customer's credit: a payment into their prepaid wallet in the line's currency (created
// when missing) and the wallet credit it pays for.
func (s *paymentMatchingService) payWallet(ctx context.Context, line *banktransaction.BankTransaction, customerID string, amount decimal.Decimal, token string) (*payment.Payment, error) {
	wallets := NewWalletService(s.ServiceParams)
	w, err := wallets.EnsurePrepaidWallet(ctx, customerID, line.Currency)
	if err != nil {
		return nil, err
	}
	p := s.linePayment(ctx, line, types.PaymentDestinationTypeWallet, w.ID, amount, token+":credit")
	if err := s.PaymentRepo.Create(ctx, p); err != nil {
		return nil, err
	}
	err = wallets.CreditWallet(ctx, &wallet.WalletOperation{
		WalletID:          w.ID,
		Type:              types.TransactionTypeCredit,
		Amount:            amount,
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		ReferenceType:     types.WalletTxReferenceTypePayment,
		ReferenceID:       p.ID,
		Description:       "Bank payment kept as credit",
		Metadata:          types.Metadata{"payment_id": p.ID, "bank_transaction_id": line.ID},
		IdempotencyKey:    "payment:" + p.ID + ":wallet_credit",
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// linePayment is a SUCCEEDED offline payment a confirmed line writes, dated the line's value date.
func (s *paymentMatchingService) linePayment(ctx context.Context, line *banktransaction.BankTransaction, destination types.PaymentDestinationType, destinationID string, amount decimal.Decimal, key string) *payment.Payment {
	return &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		IdempotencyKey:    "btxn:" + line.ID + ":" + key,
		DestinationType:   destination,
		DestinationID:     destinationID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            amount,
		Currency:          line.Currency,
		PaymentStatus:     types.PaymentStatusSucceeded,
		SucceededAt:       lo.ToPtr(line.ValueDate),
		BankTransactionID: &line.ID,
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
}

// invoiceStatusAfter is the invoice's payment status once amount more is paid, as the gateway payment paths compute it.
func (s *paymentMatchingService) invoiceStatusAfter(inv *invoice.Invoice, amount decimal.Decimal) types.PaymentStatus {
	remaining := inv.AmountDue.Sub(inv.AmountPaid.Add(amount))
	switch {
	case remaining.IsZero():
		return types.PaymentStatusSucceeded
	case remaining.IsNegative():
		return types.PaymentStatusOverpaid
	default:
		return types.PaymentStatusPending
	}
}

// Reopen returns a line to PENDING. Undoing a confirmation voids its payments, takes their amounts back off the
// invoices and takes the credit back out of the wallet, in one transaction; it is refused once any of it was synced to
// an external provider, or once the credit is spent. What an invoice becoming paid triggered (a subscription
// activated, purchased credit completed) stays. Reopening an IGNORED or DUPLICATE line clears the mark.
func (s *paymentMatchingService) Reopen(ctx context.Context, id string, req dto.BankTransactionReasonRequest) (*dto.BankTransactionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var voided []*payment.Payment
	var undone *banktransaction.BankTransaction
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		switch line.ReconciliationStatus {
		case types.BankTransactionStatusPending:
			return ierr.NewError("bank transaction is already pending").WithHint("Only a confirmed, ignored or duplicate line can be reopened").Mark(ierr.ErrVersionConflict)
		case types.BankTransactionStatusConfirmed:
			if voided, err = s.undoConfirmation(txCtx, line); err != nil {
				return err
			}
			undone = line
		}

		// The audit log records who reopened the line and when; ignore_reason carries why into its snapshot.
		action := lo.Ternary(undone != nil, activity.BankTransactionReversed, activity.BankTransactionReopened)
		line.ReconciliationStatus = types.BankTransactionStatusPending
		line.ConfirmedBy, line.ConfirmedAt = nil, nil
		line.IgnoreReason, line.DuplicateOfID = &req.Reason, nil
		line.UpdatedAt = clock.Now()
		return s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, action), line)
	})
	if err != nil {
		return nil, err
	}
	for _, p := range voided {
		postPaymentJournal(ctx, s.ServiceParams, p.ID)
	}
	if undone != nil {
		s.forgetPayer(ctx, undone.ID, lo.FromPtr(undone.CustomerID))
		s.Logger.Info(ctx, "undid a bank transaction confirmation; what its invoices becoming paid triggered is not reversed",
			"bank_transaction_id", undone.ID, "voided_payments", len(voided))
	}
	return s.GetBankTransaction(ctx, id)
}

// undoConfirmation voids the line's payments and reverses what each did: the invoice amount, or the wallet credit.
// Invoices are locked first, by id, then the wallet, the same order as Confirm.
func (s *paymentMatchingService) undoConfirmation(ctx context.Context, line *banktransaction.BankTransaction) ([]*payment.Payment, error) {
	payments, err := s.linePayments(ctx, line.ID)
	if err != nil {
		return nil, err
	}
	reason, err := s.undoBlockedReason(ctx, payments)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, ierr.NewError("this confirmation can no longer be undone").
			WithHint(reason).
			WithReportableDetails(map[string]any{"bank_transaction_id": line.ID}).
			Mark(ierr.ErrVersionConflict)
	}

	invoicePayments := lo.Filter(payments, func(p *payment.Payment, _ int) bool { return p.DestinationType == types.PaymentDestinationTypeInvoice })
	walletPayments := lo.Filter(payments, func(p *payment.Payment, _ int) bool { return p.DestinationType == types.PaymentDestinationTypeWallet })
	sort.Slice(invoicePayments, func(i, j int) bool { return invoicePayments[i].DestinationID < invoicePayments[j].DestinationID })

	// Refuse a spent credit before changing anything; takeBackCredit checks again under the wallet lock.
	for _, p := range walletPayments {
		credit, err := s.paymentCredit(ctx, p)
		if err != nil {
			return nil, err
		}
		if err := s.checkUnspent(credit); err != nil {
			return nil, err
		}
	}

	invoices := NewInvoiceService(s.ServiceParams)
	now := clock.Now()
	for _, p := range invoicePayments {
		if _, err := s.InvoiceRepo.GetForUpdate(ctx, p.DestinationID); err != nil {
			return nil, err
		}
		if err := invoices.UnapplyPayment(ctx, p.DestinationID, p.Amount); err != nil {
			return nil, err
		}
	}
	for _, p := range walletPayments {
		if err := s.takeBackCredit(ctx, p); err != nil {
			return nil, err
		}
	}
	for _, p := range payments {
		p.PaymentStatus, p.VoidedAt = types.PaymentStatusVoided, &now
		if p.Metadata == nil {
			p.Metadata = types.Metadata{}
		}
		p.Metadata[paymentMetadataUndone] = "true"
		if err := s.PaymentRepo.Update(ctx, p); err != nil {
			return nil, err
		}
	}
	return payments, nil
}

// paymentMetadataUndone marks a payment voided by undoing its bank line's confirmation, so the line's current payments
// can be told apart from those of an earlier confirmation.
const paymentMetadataUndone = "bank_transaction_undone"

// byInvoiceID orders split lines by invoice id, the order invoices are locked in.
func (s *paymentMatchingService) byInvoiceID(lines []types.BankTransactionSplitLine) []types.BankTransactionSplitLine {
	sorted := append([]types.BankTransactionSplitLine(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].InvoiceID < sorted[j].InvoiceID })
	return sorted
}

// sameConfirmation answers a confirm on a CONFIRMED line: nil when it repeats the confirmed choice (a retry), else 409.
func (s *paymentMatchingService) sameConfirmation(line *banktransaction.BankTransaction, req dto.ConfirmBankTransactionRequest) error {
	sameCustomer := req.CustomerID == nil || strings.TrimSpace(*req.CustomerID) == lo.FromPtr(line.CustomerID)
	if sameCustomer && (req.Split == nil || s.sameSplit(req.Split, line.Split)) {
		return nil
	}
	return ierr.NewError("bank transaction is already confirmed with another choice").
		WithHint("Undo the confirmation first to place the money differently").
		WithReportableDetails(map[string]any{"bank_transaction_id": line.ID}).
		Mark(ierr.ErrVersionConflict)
}

// sameSplit compares two splits regardless of line order.
func (s *paymentMatchingService) sameSplit(a, b *types.BankTransactionSplit) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !a.CreditAmount.Equal(b.CreditAmount) || !a.WrittenOffAmount.Equal(b.WrittenOffAmount) || len(a.Lines) != len(b.Lines) {
		return false
	}
	amounts := lo.SliceToMap(b.Lines, func(l types.BankTransactionSplitLine) (string, decimal.Decimal) { return l.InvoiceID, l.Amount })
	return lo.EveryBy(a.Lines, func(l types.BankTransactionSplitLine) bool {
		amount, ok := amounts[l.InvoiceID]
		return ok && amount.Equal(l.Amount)
	})
}

// takeBackCredit debits the credit a wallet payment paid for, reading it again under the wallet lock that spending
// takes too; it is refused once any of it is spent.
//
// LockWithWait sets the transaction's lock_timeout (30s) for the rest of the transaction. That is fine here: the wallet
// is the last lock taken, after every invoice row, and what follows only touches rows this transaction already holds
// (the line, its own payments) or the wallet it now owns.
func (s *paymentMatchingService) takeBackCredit(ctx context.Context, p *payment.Payment) error {
	unlocked, err := s.paymentCredit(ctx, p)
	if err != nil {
		return err
	}
	if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: unlocked.WalletID}); err != nil {
		return ierr.WithError(err).WithHint("Failed to acquire wallet lock").Mark(ierr.ErrInternal)
	}
	credit, err := s.WalletRepo.GetTransactionByID(ctx, unlocked.ID)
	if err != nil {
		return err
	}
	if err := s.checkUnspent(credit); err != nil {
		return err
	}
	return NewWalletService(s.ServiceParams).DebitWallet(ctx, &wallet.WalletOperation{
		WalletID:          credit.WalletID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      credit.CreditAmount,
		ParentCreditTxID:  credit.ID,
		TransactionReason: types.TransactionReasonManualBalanceDebit,
		ReferenceType:     types.WalletTxReferenceTypePayment,
		ReferenceID:       p.ID,
		Description:       "Bank payment confirmation undone",
		Metadata:          types.Metadata{"payment_id": p.ID},
		IdempotencyKey:    "payment:" + p.ID + ":wallet_credit_reversed",
	})
}

// paymentCredit is the wallet credit a WALLET payment paid for.
func (s *paymentMatchingService) paymentCredit(ctx context.Context, p *payment.Payment) (*wallet.Transaction, error) {
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.ReferenceType = lo.ToPtr(string(types.WalletTxReferenceTypePayment))
	filter.ReferenceID = &p.ID
	filter.Type = lo.ToPtr(types.TransactionTypeCredit)
	credits, err := s.WalletRepo.ListWalletTransactions(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(credits) == 0 {
		return nil, ierr.NewErrorf("no wallet credit for payment %s", p.ID).WithHint("The wallet credit of this payment was not found").Mark(ierr.ErrNotFound)
	}
	return credits[0], nil
}

// checkUnspent refuses to take back a credit some of which was already used.
func (s *paymentMatchingService) checkUnspent(credit *wallet.Transaction) error {
	if credit.CreditsAvailable.LessThan(credit.CreditAmount) {
		return ierr.NewError("the credit is already spent").
			WithHint("Some of the credit this line added was used from the wallet, so the confirmation can no longer be undone").
			WithReportableDetails(map[string]any{"wallet_transaction_id": credit.ID, "credits_available": credit.CreditsAvailable.String()}).
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

// linePayments are the payments the line's current confirmation wrote, in any status; payments voided by undoing an
// earlier confirmation are left out.
func (s *paymentMatchingService) linePayments(ctx context.Context, lineID string) ([]*payment.Payment, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.BankTransactionID = &lineID
	payments, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.Filter(payments, func(p *payment.Payment, _ int) bool { return p.Metadata[paymentMetadataUndone] != "true" }), nil
}

// undoBlockedReason says why a confirmation can no longer be undone: one of its payments, or an invoice it paid, is
// linked to an external provider (an accounting or invoicing sync such as QuickBooks, Xero, Zoho or Stripe), so the
// money may have left Flexprice; or one of its payments was refunded or voided since. Empty when undo is safe.
func (s *paymentMatchingService) undoBlockedReason(ctx context.Context, payments []*payment.Payment) (string, error) {
	if len(payments) == 0 {
		return "", nil
	}
	// A payment refunded or voided since confirming means the money moved again; undoing would pay it twice.
	for _, p := range payments {
		if p.PaymentStatus != types.PaymentStatusSucceeded && p.PaymentStatus != types.PaymentStatusOverpaid {
			return "payment " + p.ID + " is " + strings.ToLower(string(p.PaymentStatus)) + " since it was confirmed; undo is not possible", nil
		}
	}
	checks := []struct {
		entityType types.IntegrationEntityType
		ids        []string
		noun       string
	}{
		{types.IntegrationEntityTypePayment, lo.Map(payments, func(p *payment.Payment, _ int) string { return p.ID }), "payment"},
		{types.IntegrationEntityTypeInvoice, lo.FilterMap(payments, func(p *payment.Payment, _ int) (string, bool) {
			return p.DestinationID, p.DestinationType == types.PaymentDestinationTypeInvoice
		}), "invoice"},
	}
	for _, check := range checks {
		if len(check.ids) == 0 {
			continue
		}
		filter := &types.EntityIntegrationMappingFilter{QueryFilter: types.NewNoLimitQueryFilter(), EntityType: check.entityType, EntityIDs: lo.Uniq(check.ids)}
		mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
		if err != nil {
			return "", err
		}
		if len(mappings) > 0 {
			return check.noun + " " + mappings[0].EntityID + " is synced to " + mappings[0].ProviderType + "; undo it there first", nil
		}
	}
	return "", nil
}
