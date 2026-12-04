package service

import (
	"context"
	"errors"

	cerrors "github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// hookDB runs post-commit hooks the way the real client does: after fn succeeds, and never after it fails.
type hookDB struct{ postgres.IClient }

func (d hookDB) WithTx(ctx context.Context, fn func(context.Context) error) error {
	if types.RegisterPostCommit(ctx, func() {}) {
		return fn(ctx)
	}
	txCtx := types.WithPostCommitHooks(ctx)
	if err := fn(txCtx); err != nil {
		types.DiscardPostCommitHooks(txCtx)
		return err
	}
	types.RunPostCommitHooks(txCtx)
	return nil
}

// lockOrderInvoices records the order invoices are row-locked in.
type lockOrderInvoices struct {
	invoice.Repository
	locked []string
}

func (r *lockOrderInvoices) GetForUpdate(ctx context.Context, id string) (*invoice.Invoice, error) {
	r.locked = append(r.locked, id)
	return r.Repository.GetForUpdate(ctx, id)
}

// failingLines fails the line's final update, after the confirmation has written its payments and wallet credit.
type failingLines struct{ banktransaction.Repository }

func (r failingLines) Update(context.Context, *banktransaction.BankTransaction) error {
	return errors.New("forced failure")
}

func (s *PaymentMatchingSuite) webhooks(name types.WebhookEventName) int {
	return lo.CountBy(s.GetPublishedWebhooks(), func(e *types.WebhookEvent) bool { return e.EventName == name })
}

// A payment refunded or voided since the confirmation means the money moved again: undo is refused, and says so.
func (s *PaymentMatchingSuite) TestUndoIsBlockedWhenALinePaymentChanged() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	confirmed, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)

	p, err := s.GetStores().PaymentRepo.Get(ctx, confirmed.Payments[0].ID)
	s.Require().NoError(err)
	p.PaymentStatus = types.PaymentStatusRefunded
	s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))

	line, err := s.matching.GetBankTransaction(ctx, ember.ID)
	s.Require().NoError(err)
	s.False(line.CanUndo)
	s.Require().NotNil(line.UndoBlockedReason)
	s.Contains(*line.UndoBlockedReason, "refunded")
	s.Len(line.Payments, 1, "the drawer still shows the refunded payment")

	_, err = s.matching.Reopen(ctx, ember.ID, dto.BankTransactionReasonRequest{Reason: "undo"})
	s.True(ierr.IsVersionConflict(err), "%v", err)
	s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, ember.ID).ReconciliationStatus)
}

// A payment a bank line wrote changes only through the line: no status change or delete from the payments API.
func (s *PaymentMatchingSuite) TestBankLinePaymentsCannotBeEditedDirectly() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	confirmed, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	paymentID := confirmed.Payments[0].ID
	payments := NewPaymentService(s.params)

	_, err = payments.UpdatePayment(ctx, paymentID, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(types.PaymentStatusVoided))})
	s.True(ierr.IsVersionConflict(err), "%v", err)
	s.Contains(cerrors.FlattenHints(err), "undo the bank line instead")
	s.True(ierr.IsVersionConflict(payments.DeletePayment(ctx, paymentID)))

	p, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, p.PaymentStatus)
	s.True(s.invoice(ctx, "inv_MOCK-ND-45").AmountRemaining.IsZero())
}

// Confirm and undo lock invoices in id order, then the wallet, whatever order the split lists them in.
func (s *PaymentMatchingSuite) TestConfirmAndUndoLockInvoicesInIDOrder() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	iris := s.classifications(ctx)["IRIS ENERGY LLC"]
	recorder := &lockOrderInvoices{Repository: s.GetStores().InvoiceRepo}
	params := s.params
	params.InvoiceRepo = recorder
	matching := NewPaymentMatchingService(params)

	reversed := split(0, 0, pays("inv_MOCK-OD-44-3", 6964), pays("inv_MOCK-OD-44-2", 6693))
	_, err := matching.Confirm(ctx, iris.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_iris"), Split: reversed})
	s.Require().NoError(err)
	s.Equal([]string{"inv_MOCK-OD-44-2", "inv_MOCK-OD-44-3"}, recorder.locked)

	recorder.locked = nil
	_, err = matching.Reopen(ctx, iris.ID, dto.BankTransactionReasonRequest{Reason: "lock order"})
	s.Require().NoError(err)
	s.Equal([]string{"inv_MOCK-OD-44-2", "inv_MOCK-OD-44-3"}, recorder.locked)
}

// Confirming a confirmed line again is a safe retry only with the same choice.
func (s *PaymentMatchingSuite) TestReconfirmWithAnotherSplitIsAConflict() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	delta := s.classifications(ctx)["DELTA FOODS"]
	first := split(332, 0, pays("inv_MOCK-ND-44", 8668))
	_, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_delta_foods"), Split: first})
	s.Require().NoError(err)

	again, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_delta_foods"), Split: first})
	s.Require().NoError(err, "the same choice is a retry")
	s.Len(again.Payments, 2)
	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err, "no choice at all is a retry too")

	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{Split: split(0, 332, pays("inv_MOCK-ND-44", 8668))})
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember")})
	s.True(ierr.IsVersionConflict(err), "another customer: %v", err)
	s.Len(lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == delta.ID }), 2)
}

// An invoice an open checkout session gates is not paid from a bank line, as UpdatePaymentStatus refuses it.
func (s *PaymentMatchingSuite) TestConfirmRespectsTheCheckoutGate() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	inv := s.invoice(ctx, "inv_MOCK-ND-45")
	inv.SourceType = types.InvoiceSourceTypeCheckout
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, &domainCheckout.CheckoutSession{
		ID: "cs_gate", CustomerID: "cust_ember", CheckoutStatus: types.CheckoutStatusInitiated,
		CheckoutInvoiceID: lo.ToPtr(inv.ID), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	_, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().Error(err)
	s.Contains(cerrors.FlattenHints(err), "Cancel the checkout session")
	s.Empty(s.payments(ctx))
	s.Equal(types.BankTransactionStatusPending, s.line(ctx, ember.ID).ReconciliationStatus)
}

// The invoice a bank line settles is paid on the line's value date.
func (s *PaymentMatchingSuite) TestConfirmDatesTheInvoicePaymentByValueDate() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	_, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	inv := s.invoice(ctx, "inv_MOCK-ND-45")
	s.Require().NotNil(inv.PaidAt)
	s.Equal("2026-11-20", inv.PaidAt.Format("2006-01-02"))
}

// The latest confirmation wins an alias: a payer confirmed for another customer moves its alias there.
func (s *PaymentMatchingSuite) TestALaterConfirmationMovesTheAlias() {
	ctx := s.GetContext()
	csv := "Date,Narration,Payer,Credit,Currency\n" +
		"2026-11-20,NEFT CR 1,Willow Media Pvt Ltd,6579.00,USD\n" +
		"2026-11-21,NEFT CR 2,Willow Media Pvt Ltd,6000.00,USD\n"
	done := s.importData(ctx, "moves.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Alias Bank"})
	_, err := s.matching.Confirm(ctx, done.Rows[0].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow"), Split: split(0, 0, pays("inv_MOCK-OD-33-1", 6579))})
	s.Require().NoError(err)
	_, err = s.matching.Confirm(ctx, done.Rows[1].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_orchid"), Split: split(0, 0, pays("inv_MOCK-CH-15-1", 6000))})
	s.Require().NoError(err)

	aliases, err := s.matching.ListCustomerAliases(ctx, "", nil)
	s.Require().NoError(err)
	s.Require().Len(aliases.Items, 1)
	s.Equal("WILLOW MEDIA", aliases.Items[0].Value)
	s.Equal("cust_orchid", aliases.Items[0].Customer.ID, "the correction is learned")
}

// Wallet webhooks and invoice payment effects wait for the confirmation to commit; a rollback emits none.
func (s *PaymentMatchingSuite) TestARolledBackConfirmEmitsNoWalletOrInvoiceEvents() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	delta := s.classifications(ctx)["DELTA FOODS"]
	params := s.params
	params.DB = hookDB{s.GetDB()}
	params.BankTransactionRepo = failingLines{s.GetStores().BankTransactionRepo}
	before := s.webhooks(types.WebhookEventWalletTransactionCreated)
	beforeInvoice := s.webhooks(types.WebhookEventInvoiceUpdatePayment)

	_, err := NewPaymentMatchingService(params).Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().Error(err)
	s.Equal(before, s.webhooks(types.WebhookEventWalletTransactionCreated), "no wallet event from a rolled-back confirm")
	s.Equal(beforeInvoice, s.webhooks(types.WebhookEventInvoiceUpdatePayment), "no invoice payment event either")

	// The in-memory stores keep the failed attempt's writes (they do not roll back), so the committed run confirms
	// another line: Granite's money kept whole as credit.
	params.BankTransactionRepo = s.GetStores().BankTransactionRepo
	granite := s.classifications(ctx)["GRANITE SYSTEMS INC"]
	_, err = NewPaymentMatchingService(params).Confirm(ctx, granite.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_granite"), Split: split(4000, 0, pays("inv_MOCK-ND-22", 1000))})
	s.Require().NoError(err)
	s.Equal(before+1, s.webhooks(types.WebhookEventWalletTransactionCreated), "the committed confirm emits its wallet event")
	s.Greater(s.webhooks(types.WebhookEventInvoiceUpdatePayment), beforeInvoice)
}

// ReconcilePaymentStatus inside a caller's transaction (QuickBooks, bank confirms) runs its effects after the commit.
func (s *PaymentMatchingSuite) TestReconcilePaymentStatusInsideATransactionWaitsForTheCommit() {
	ctx := s.GetContext()
	params := s.params
	params.DB = hookDB{s.GetDB()}
	invoices := NewInvoiceService(params)
	before := s.webhooks(types.WebhookEventInvoiceUpdatePayment)
	amount := decimal.NewFromInt(100)

	err := params.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := invoices.ReconcilePaymentStatus(txCtx, "inv_MOCK-ND-45", types.PaymentStatusPending, &amount); err != nil {
			return err
		}
		s.Equal(before, s.webhooks(types.WebhookEventInvoiceUpdatePayment), "nothing is emitted before the commit")
		return errors.New("rolled back")
	})
	s.Require().Error(err)
	s.Equal(before, s.webhooks(types.WebhookEventInvoiceUpdatePayment), "nor after a rollback")

	s.Require().NoError(params.DB.WithTx(ctx, func(txCtx context.Context) error {
		return invoices.ReconcilePaymentStatus(txCtx, "inv_MOCK-ND-45", types.PaymentStatusPending, &amount)
	}))
	s.Equal(before+1, s.webhooks(types.WebhookEventInvoiceUpdatePayment), "emitted once the transaction commits")
}

// A batch confirms only lines in the currency the person is looking at.
func (s *PaymentMatchingSuite) TestConfirmBatchKeepsToTheCurrency() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	inr, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{Currency: "INR"})
	s.Require().NoError(err)
	s.Zero(inr.Confirmed, "every exact match is in usd")
	s.Empty(s.payments(ctx))

	ember := s.classifications(ctx)["EMBER FOODS"]
	byID, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{IDs: []string{ember.ID}, Currency: "inr"})
	s.Require().NoError(err)
	s.Equal(1, byID.Skipped, "a listed line in another currency is skipped")

	usd, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{Currency: "USD"})
	s.Require().NoError(err)
	s.Equal(3, usd.Confirmed)
}
