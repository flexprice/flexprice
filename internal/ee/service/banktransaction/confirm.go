package banktransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/ee/service"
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
	if _, err := s.confirm(ctx, id, req, nil); err != nil {
		return nil, err
	}
	return s.GetBankTransaction(ctx, id)
}

// confirmGuard passes a line, read under its lock, that a confirmation no person made (a batch, auto-apply) may confirm.
type confirmGuard func(ctx context.Context, line *bankline.BankTransaction) (bool, error)

// exactGuard passes a PENDING exact suggestion with a split, in the currency when one is set.
func (s *paymentMatchingService) exactGuard(currency string) confirmGuard {
	return func(_ context.Context, line *bankline.BankTransaction) (bool, error) {
		return s.isExactSuggestion(line, currency), nil
	}
}

// confirm confirms the line: batchConfirmed, batchAlreadyConfirmed, or batchSkipped when the guard refuses it.
func (s *paymentMatchingService) confirm(ctx context.Context, id string, req dto.ConfirmBankTransactionRequest, guard confirmGuard) (string, error) {
	result := batchConfirmed
	var confirmed *bankline.BankTransaction
	var paymentIDs []string
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if line.ReconciliationStatus == types.BankTransactionStatusConfirmed {
			result = batchAlreadyConfirmed
			return s.sameConfirmation(line, req)
		}
		if guard != nil {
			ok, err := guard(txCtx, line)
			if err != nil {
				return err
			}
			if !ok {
				result = batchSkipped
				return nil
			}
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
		if types.GetUserID(txCtx) == types.ActorIDBankAutoApply {
			// The evidence is a suggestion field, saved only while the line is still PENDING.
			evidence := *line.Evidence()
			evidence.AutoApplied, evidence.AutoApplyError = true, ""
			line.MatchEvidence, line.UpdatedAt = &evidence, now
			if err := s.BankTransactionRepo.SaveSuggestion(txCtx, line); err != nil {
				return err
			}
		}
		line.ReconciliationStatus = types.BankTransactionStatusConfirmed
		line.CustomerID, line.Split = lo.EmptyableToPtr(customerID), split
		line.ConfirmedBy, line.ConfirmedAt = lo.EmptyableToPtr(types.GetUserID(txCtx)), &now
		line.UpdatedAt = now
		confirmed = line
		if err := s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, activity.BankTransactionConfirmed), line); err != nil {
			return err
		}
		return s.refreshDisplaced(txCtx, line, customerID, split)
	})
	if err != nil {
		return "", err
	}
	for _, paymentID := range paymentIDs {
		service.PostPaymentJournal(ctx, s.ServiceParams, paymentID)
	}
	if confirmed != nil {
		s.learnPayer(ctx, confirmed, lo.FromPtr(confirmed.CustomerID))
	}
	return result, nil
}

// isExactSuggestion is a PENDING line whose suggestion is an exact match with a split, in the currency when one is set.
func (s *paymentMatchingService) isExactSuggestion(line *bankline.BankTransaction, currency string) bool {
	return line.IsPending() && lo.FromPtr(line.Classification) == types.MatchClassificationExactMatch && line.ChosenSplit() != nil &&
		(currency == "" || types.IsMatchingCurrency(line.Currency, currency))
}

// refreshDisplaced suggests again, in the confirmation's transaction, the other pending lines whose suggestion (split
// or candidates) names an invoice this confirmation pays, so none keeps pointing at money already placed.
func (s *paymentMatchingService) refreshDisplaced(ctx context.Context, line *bankline.BankTransaction, customerID string, split *types.BankTransactionSplit) error {
	paid := lo.SliceToMap(split.Lines, func(l types.BankTransactionSplitLine) (string, bool) { return l.InvoiceID, true })
	if len(paid) == 0 {
		return nil
	}
	open, err := s.pendingLines(ctx)
	if err != nil {
		return err
	}
	displaced := map[string]*types.DisplacedBy{}
	for _, other := range open {
		if other.ID == line.ID {
			continue
		}
		// A suggestion names invoices in its split, or only as candidates when a person must choose.
		var invoiceIDs []string
		for _, c := range other.Evidence().Candidates {
			if paid[c.InvoiceID] {
				invoiceIDs = append(invoiceIDs, c.InvoiceID)
			}
		}
		if other.SuggestedSplit != nil {
			for _, l := range other.SuggestedSplit.Lines {
				if paid[l.InvoiceID] {
					invoiceIDs = append(invoiceIDs, l.InvoiceID)
				}
			}
		}
		invoiceIDs = lo.Uniq(invoiceIDs)
		if len(invoiceIDs) > 0 {
			displaced[other.ID] = &types.DisplacedBy{BankTransactionID: line.ID, ValueDate: line.ValueDate, InvoiceIDs: invoiceIDs}
		}
	}
	if len(displaced) == 0 {
		return nil
	}
	_, err = s.classify(ctx, classifyScope{lineIDs: lo.Keys(displaced), customerIDs: []string{customerID}, displaced: displaced})
	return err
}

// payInvoice writes one split line: a SUCCEEDED payment for the invoice, applied under the invoice lock.
func (s *paymentMatchingService) payInvoice(ctx context.Context, line *bankline.BankTransaction, customerID string, l types.BankTransactionSplitLine, token string) (*payment.Payment, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, l.InvoiceID)
	if err != nil {
		return nil, err
	}
	// Re-checked under the lock: the invoice may have been paid since the split was saved.
	if err := s.checkSplitInvoice(inv, l, customerID, line.Currency); err != nil {
		return nil, err
	}
	if err := service.CheckInvoiceCheckoutGate(ctx, s.ServiceParams, inv, "pay"); err != nil {
		return nil, err
	}
	invoices := service.NewInvoiceService(s.ServiceParams)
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
func (s *paymentMatchingService) payWallet(ctx context.Context, line *bankline.BankTransaction, customerID string, amount decimal.Decimal, token string) (*payment.Payment, error) {
	wallets := service.NewWalletService(s.ServiceParams)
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
func (s *paymentMatchingService) linePayment(ctx context.Context, line *bankline.BankTransaction, destination types.PaymentDestinationType, destinationID string, amount decimal.Decimal, key string) *payment.Payment {
	return &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		IdempotencyKey:    linePaymentKey(line.ID, key),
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

// linePaymentKey is a payment's idempotency key: a hash of the line and the confirmation's destination key, so it
// fits payments.idempotency_key (varchar(50)) whatever the ids' lengths.
func linePaymentKey(lineID, key string) string {
	sum := sha256.Sum256([]byte(lineID + ":" + key))
	return "btxn:" + hex.EncodeToString(sum[:])[:40]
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
	var undone *bankline.BankTransaction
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
		if err := s.BankTransactionRepo.Update(activity.WithAction(txCtx, line.ID, action), line); err != nil {
			return err
		}
		if undone == nil {
			return nil
		}
		// The customer's invoices are open again: their pending lines, this one included, are suggested afresh.
		_, err = s.classify(txCtx, classifyScope{customerIDs: []string{lo.FromPtr(undone.CustomerID)}})
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, p := range voided {
		service.PostPaymentJournal(ctx, s.ServiceParams, p.ID)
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
func (s *paymentMatchingService) undoConfirmation(ctx context.Context, line *bankline.BankTransaction) ([]*payment.Payment, error) {
	byLine, err := s.linePayments(ctx, []string{line.ID})
	if err != nil {
		return nil, err
	}
	payments := byLine[line.ID]
	blockers, err := s.undoBlockers(ctx, byLine)
	if err != nil {
		return nil, err
	}
	if reason := blockers[line.ID]; reason != "" {
		return nil, ierr.NewError("this confirmation can no longer be undone").
			WithHint(reason).
			WithReportableDetails(map[string]any{"bank_transaction_id": line.ID}).
			Mark(ierr.ErrVersionConflict)
	}

	invoicePayments := lo.Filter(payments, func(p *payment.Payment, _ int) bool { return p.DestinationType == types.PaymentDestinationTypeInvoice })
	walletPayments := lo.Filter(payments, func(p *payment.Payment, _ int) bool { return p.DestinationType == types.PaymentDestinationTypeWallet })
	sort.Slice(invoicePayments, func(i, j int) bool { return invoicePayments[i].DestinationID < invoicePayments[j].DestinationID })

	invoices := service.NewInvoiceService(s.ServiceParams)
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
		p.Metadata[types.PaymentMetadataBankTransactionUndone] = "true"
		if err := s.PaymentRepo.Update(ctx, p); err != nil {
			return nil, err
		}
	}
	return payments, nil
}

// byInvoiceID orders split lines by invoice id, the order invoices are locked in.
func (s *paymentMatchingService) byInvoiceID(lines []types.BankTransactionSplitLine) []types.BankTransactionSplitLine {
	sorted := append([]types.BankTransactionSplitLine(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].InvoiceID < sorted[j].InvoiceID })
	return sorted
}

// sameConfirmation answers a confirm on a CONFIRMED line: nil when it repeats the confirmed choice (a retry), else 409.
func (s *paymentMatchingService) sameConfirmation(line *bankline.BankTransaction, req dto.ConfirmBankTransactionRequest) error {
	sameCustomer := req.CustomerID == nil || strings.TrimSpace(*req.CustomerID) == lo.FromPtr(line.CustomerID)
	if sameCustomer && (req.Split == nil || s.sameSplit(req.Split, line.Split)) {
		return nil
	}
	return ierr.NewError("bank transaction is already confirmed with another choice").
		WithHint("Undo the confirmation first to place the money differently").
		WithReportableDetails(map[string]any{"bank_transaction_id": line.ID}).
		Mark(ierr.ErrVersionConflict)
}

// sameSplit compares two splits regardless of line order; a split naming an invoice twice is never the same.
func (s *paymentMatchingService) sameSplit(a, b *types.BankTransactionSplit) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !a.CreditAmount.Equal(b.CreditAmount) || !a.WrittenOffAmount.Equal(b.WrittenOffAmount) || len(a.Lines) != len(b.Lines) {
		return false
	}
	invoiceID := func(l types.BankTransactionSplitLine, _ int) string { return l.InvoiceID }
	if len(lo.Uniq(lo.Map(a.Lines, invoiceID))) != len(a.Lines) {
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
	return service.NewWalletService(s.ServiceParams).DebitWallet(ctx, &wallet.WalletOperation{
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

// linePayments are the payments each line's current confirmation wrote, in any status, read in one query; payments
// voided by undoing an earlier confirmation are left out.
func (s *paymentMatchingService) linePayments(ctx context.Context, lineIDs []string) (map[string][]*payment.Payment, error) {
	byLine := map[string][]*payment.Payment{}
	if len(lineIDs) == 0 {
		return byLine, nil
	}
	filter := types.NewNoLimitPaymentFilter()
	filter.BankTransactionIDs = lineIDs
	payments, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, p := range payments {
		if p.Metadata[types.PaymentMetadataBankTransactionUndone] != "true" {
			byLine[lo.FromPtr(p.BankTransactionID)] = append(byLine[lo.FromPtr(p.BankTransactionID)], p)
		}
	}
	return byLine, nil
}

// undoBlockers says, per line, why its confirmation can no longer be undone; a line not in the map can be undone. A
// line is blocked once one of its payments was refunded or voided since; once a payment or an invoice it paid is
// synced to an external provider (QuickBooks, Xero, Zoho, Stripe), so the money may have left Flexprice; once an
// invoice it paid was voided, which moves the invoice's payments to the wallet; or once the credit it added is spent.
func (s *paymentMatchingService) undoBlockers(ctx context.Context, paymentsByLine map[string][]*payment.Payment) (map[string]string, error) {
	var paymentIDs, invoiceIDs []string
	for _, payments := range paymentsByLine {
		for _, p := range payments {
			paymentIDs = append(paymentIDs, p.ID)
			if p.DestinationType == types.PaymentDestinationTypeInvoice {
				invoiceIDs = append(invoiceIDs, p.DestinationID)
			}
		}
	}
	syncedPayments, err := s.syncedEntities(ctx, types.IntegrationEntityTypePayment, paymentIDs)
	if err != nil {
		return nil, err
	}
	syncedInvoices, err := s.syncedEntities(ctx, types.IntegrationEntityTypeInvoice, invoiceIDs)
	if err != nil {
		return nil, err
	}
	voided, err := s.voidedInvoices(ctx, invoiceIDs)
	if err != nil {
		return nil, err
	}

	blocked := map[string]string{}
	for lineID, payments := range paymentsByLine {
		for _, p := range payments {
			reason, err := s.undoBlockedBy(ctx, p, syncedPayments, syncedInvoices, voided)
			if err != nil {
				return nil, err
			}
			if reason != "" {
				blocked[lineID] = reason
				break
			}
		}
	}
	return blocked, nil
}

// undoBlockedBy is why one payment keeps its line's confirmation from being undone, or "".
func (s *paymentMatchingService) undoBlockedBy(ctx context.Context, p *payment.Payment, syncedPayments, syncedInvoices map[string]string, voided map[string]bool) (string, error) {
	isInvoice := p.DestinationType == types.PaymentDestinationTypeInvoice
	switch {
	case p.PaymentStatus != types.PaymentStatusSucceeded && p.PaymentStatus != types.PaymentStatusOverpaid:
		// The money moved again; undoing would pay it twice.
		return "payment " + p.ID + " is " + strings.ToLower(string(p.PaymentStatus)) + " since it was confirmed; undo is not possible", nil
	case syncedPayments[p.ID] != "":
		return "payment " + p.ID + " is synced to " + syncedPayments[p.ID] + "; undo it there first", nil
	case isInvoice && syncedInvoices[p.DestinationID] != "":
		return "invoice " + p.DestinationID + " is synced to " + syncedInvoices[p.DestinationID] + "; undo it there first", nil
	case isInvoice && voided[p.DestinationID]:
		return "invoice " + p.DestinationID + " was voided since it was paid, which moved its payments to the wallet; undo is not possible", nil
	case p.DestinationType == types.PaymentDestinationTypeWallet:
		credit, err := s.paymentCredit(ctx, p)
		if err != nil {
			return "", err
		}
		if credit.CreditsAvailable.LessThan(credit.CreditAmount) {
			return "some of the credit this line added was used from the wallet; undo is not possible", nil
		}
	}
	return "", nil
}

// syncedEntities are the entities, of those listed, linked to an external provider: id to provider.
func (s *paymentMatchingService) syncedEntities(ctx context.Context, entityType types.IntegrationEntityType, ids []string) (map[string]string, error) {
	synced := map[string]string{}
	if len(ids) == 0 {
		return synced, nil
	}
	filter := &types.EntityIntegrationMappingFilter{QueryFilter: types.NewNoLimitQueryFilter(), EntityType: entityType, EntityIDs: lo.Uniq(ids)}
	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, m := range mappings {
		synced[m.EntityID] = m.ProviderType
	}
	return synced, nil
}

// voidedInvoices are the invoices, of those listed, that are VOIDED.
func (s *paymentMatchingService) voidedInvoices(ctx context.Context, ids []string) (map[string]bool, error) {
	voided := map[string]bool{}
	if len(ids) == 0 {
		return voided, nil
	}
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = lo.Uniq(ids)
	filter.SkipLineItems = true
	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, inv := range invoices {
		voided[inv.ID] = inv.InvoiceStatus == types.InvoiceStatusVoided
	}
	return voided, nil
}
