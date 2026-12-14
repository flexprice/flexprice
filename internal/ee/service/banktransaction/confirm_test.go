package banktransaction

import (
	"context"
	"errors"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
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

// committedThenDB is hookDB that runs then once the outermost transaction commits, before its post-commit hooks: a
// client hanging up, or the store failing, right after the change is stored.
type committedThenDB struct {
	postgres.IClient
	then func()
}

func (d committedThenDB) WithTx(ctx context.Context, fn func(context.Context) error) error {
	if types.RegisterPostCommit(ctx, func() {}) {
		return fn(ctx)
	}
	txCtx := types.WithPostCommitHooks(ctx)
	if err := fn(txCtx); err != nil {
		types.DiscardPostCommitHooks(txCtx)
		return err
	}
	d.then()
	types.RunPostCommitHooks(txCtx)
	return nil
}

// unreadableLines is a line store that, once failing is set, fails every read, and fails reads on a cancelled ctx
// as Postgres does.
type unreadableLines struct {
	bankline.Repository
	failing *bool
}

func (r unreadableLines) Get(ctx context.Context, id string) (*bankline.BankTransaction, error) {
	if *r.failing {
		return nil, errors.New("store unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.Repository.Get(ctx, id)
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

// refundedAfterRead is a payment store where a refund lands right after undo reads the line's payments.
type refundedAfterRead struct{ payment.Repository }

func (r refundedAfterRead) List(ctx context.Context, filter *types.PaymentFilter) ([]*payment.Payment, error) {
	payments, err := r.Repository.List(ctx, filter)
	if err != nil || len(filter.BankTransactionIDs) == 0 {
		return payments, err
	}
	for _, p := range payments {
		refunded := *p
		refunded.PaymentStatus = types.PaymentStatusPartiallyRefunded
		if err := r.Repository.Update(ctx, &refunded); err != nil {
			return nil, err
		}
	}
	return payments, nil
}

// reclassifiedLines is a line store where a classification run changes the line between a batch's read and its lock.
type reclassifiedLines struct{ bankline.Repository }

func (r reclassifiedLines) GetForUpdate(ctx context.Context, id string) (*bankline.BankTransaction, error) {
	line, err := r.Repository.GetForUpdate(ctx, id)
	if err != nil {
		return nil, err
	}
	line.Classification = lo.ToPtr(types.MatchClassificationPartialPayment)
	return line, nil
}

// failingLines fails the line's final update, after the confirmation has written its payments.
type failingLines struct{ bankline.Repository }

func (r failingLines) Update(context.Context, *bankline.BankTransaction) error {
	return errors.New("forced failure")
}

func (s *PaymentMatchingSuite) webhooks(name types.WebhookEventName) int {
	return lo.CountBy(s.GetPublishedWebhooks(), func(e *types.WebhookEvent) bool { return e.EventName == name })
}

// Once the money moved again (a payment refunded, an invoice it paid voided), undo is refused, and says so.
func (s *PaymentMatchingSuite) TestUndoIsBlockedWhenALinePaymentChanged() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	tests := []struct {
		name   string
		payer  string
		change func(p *payment.Payment)
		reason string
	}{
		{"a refund credit note on the invoice it paid", "EMBER FOODS", func(p *payment.Payment) {
			// A real refund: a credit note on the paid invoice. It leaves the payment SUCCEEDED and records the refund
			// on the invoice and as a refund row naming the payment.
			s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{ID: "li_ember", InvoiceID: p.DestinationID,
				CustomerID: "cust_ember", Amount: decimal.NewFromInt(9065), Quantity: decimal.NewFromInt(1), Currency: "usd", BaseModel: types.GetDefaultBaseModel(ctx)}))
			st := s.GetStores()
			params := s.serviceParams
			params.TaxAppliedRepo, params.CreditNoteLineItemRepo, params.TaxRateRepo = st.TaxAppliedRepo, st.CreditNoteLineItemRepo, st.TaxRateRepo
			params.TaxAssociationRepo, params.WalletRepo, params.SubRepo = st.TaxAssociationRepo, st.WalletRepo, st.SubscriptionRepo
			_, err := service.NewCreditNoteService(params).CreateCreditNote(ctx, &dto.CreateCreditNoteRequest{
				InvoiceID: p.DestinationID, Reason: types.CreditNoteReasonDuplicate, ProcessCreditNote: true,
				LineItems: []dto.CreateCreditNoteLineItemRequest{{InvoiceLineItemID: "li_ember", Amount: decimal.NewFromInt(1000)}},
			})
			s.Require().NoError(err)
			paid, err := s.GetStores().PaymentRepo.Get(ctx, p.ID)
			s.Require().NoError(err)
			s.Require().Equal(types.PaymentStatusSucceeded, paid.PaymentStatus, "a refund never changes the payment's status")
		}, "refunded"},
		{"a voided invoice, whose payments moved to the wallet", "COBALT ANALYTICS", func(p *payment.Payment) {
			inv := s.invoice(ctx, p.DestinationID)
			inv.InvoiceStatus = types.InvoiceStatusVoided
			s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))
		}, "voided"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			id := got[tt.payer].ID
			confirmed, err := s.matching.Confirm(ctx, id, dto.ConfirmBankTransactionRequest{})
			s.Require().NoError(err)
			s.Require().True(confirmed.CanUndo)
			p, err := s.GetStores().PaymentRepo.Get(ctx, confirmed.Payments[0].ID)
			s.Require().NoError(err)
			tt.change(p)

			line, err := s.matching.GetBankTransaction(ctx, id)
			s.Require().NoError(err)
			s.False(line.CanUndo)
			s.Require().NotNil(line.UndoBlockedReason)
			s.Contains(*line.UndoBlockedReason, tt.reason)
			s.Len(line.Payments, 1, "the drawer still shows the payment")

			_, err = s.matching.Reopen(ctx, id, dto.BankTransactionReasonRequest{Reason: "undo"})
			s.True(ierr.IsVersionConflict(err), "%v", err)
			s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, id).ReconciliationStatus)
		})
	}
}

// A refund that lands between undo's read of the line's payments and its void makes undo a 409 that writes nothing.
func (s *PaymentMatchingSuite) TestUndoRacingARefundIsAConflict() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	confirmed, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	params := s.serviceParams
	params.PaymentRepo = refundedAfterRead{Repository: s.GetStores().PaymentRepo}

	_, err = NewPaymentMatchingService(params, nil).Reopen(ctx, ember.ID, dto.BankTransactionReasonRequest{Reason: "undo"})
	s.True(ierr.IsVersionConflict(err), "%v", err)

	p, err := s.GetStores().PaymentRepo.Get(ctx, confirmed.Payments[0].ID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusPartiallyRefunded, p.PaymentStatus, "the refund stands")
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
	payments := service.NewPaymentService(s.serviceParams)

	_, err = payments.UpdatePayment(ctx, paymentID, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(types.PaymentStatusVoided))})
	s.True(ierr.IsVersionConflict(err), "%v", err)
	s.Contains(cerrors.FlattenHints(err), "undo the bank line instead")
	s.True(ierr.IsVersionConflict(payments.DeletePayment(ctx, paymentID)))

	p, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, p.PaymentStatus)
	s.True(s.invoice(ctx, "inv_MOCK-ND-45").AmountRemaining.IsZero())

	// Metadata stays editable, but the undo marker is the line's: an edit cannot hide the payment from undo.
	_, err = payments.UpdatePayment(ctx, paymentID, dto.UpdatePaymentRequest{Metadata: &types.Metadata{"note": "seen", types.PaymentMetadataBankTransactionUndone: "true"}})
	s.Require().NoError(err)
	p, err = s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(types.Metadata{"note": "seen"}, p.Metadata)
	reopened, err := s.matching.Reopen(ctx, ember.ID, dto.BankTransactionReasonRequest{Reason: "undo"})
	s.Require().NoError(err)
	s.Empty(reopened.Payments)
	p, err = s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusVoided, p.PaymentStatus, "undo still voids it")
}

// Confirm and undo lock invoices in id order, whatever order the split lists them in.
func (s *PaymentMatchingSuite) TestConfirmAndUndoLockInvoicesInIDOrder() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	iris := s.classifications(ctx)["IRIS ENERGY LLC"]
	recorder := &lockOrderInvoices{Repository: s.GetStores().InvoiceRepo}
	params := s.serviceParams
	params.InvoiceRepo = recorder
	matching := NewPaymentMatchingService(params, nil)

	reversed := split(0, pays("inv_MOCK-OD-44-3", 6964), pays("inv_MOCK-OD-44-2", 6693))
	_, err := matching.Confirm(ctx, iris.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_iris"), Split: reversed})
	s.Require().NoError(err)
	// The invoice service locks the row again in the same transaction when it records the payment.
	s.Equal([]string{"inv_MOCK-OD-44-2", "inv_MOCK-OD-44-3"}, lo.Uniq(recorder.locked))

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
	first := split(332, pays("inv_MOCK-ND-44", 8668))
	_, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_delta_foods"), Split: first})
	s.Require().NoError(err)

	again, err := s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_delta_foods"), Split: first})
	s.Require().NoError(err, "the same choice is a retry")
	s.Len(again.Payments, 1)
	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err, "no choice at all is a retry too")

	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{Split: split(1332, pays("inv_MOCK-ND-44", 7668))})
	s.True(ierr.IsVersionConflict(err), "%v", err)
	_, err = s.matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember")})
	s.True(ierr.IsVersionConflict(err), "another customer: %v", err)
	s.Len(lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == delta.ID }), 1)

	stored := split(0, pays("inv_a", 60), pays("inv_b", 60))
	matching := s.matching.(*paymentMatchingService)
	s.True(matching.sameSplit(split(0, pays("inv_b", 60), pays("inv_a", 60)), stored), "line order does not matter")
	s.False(matching.sameSplit(split(0, pays("inv_a", 60), pays("inv_a", 60)), stored), "a split naming an invoice twice is not the stored one")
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

// The invoice a bank line settles is paid on the line's value date; its payment succeeds when it is recorded.
func (s *PaymentMatchingSuite) TestConfirmDatesTheInvoiceByValueDateAndThePaymentWhenRecorded() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	ember := s.classifications(ctx)["EMBER FOODS"]
	_, err := s.matching.Confirm(ctx, ember.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	inv := s.invoice(ctx, "inv_MOCK-ND-45")
	s.Require().NotNil(inv.PaidAt)
	// The statement's date is kept at noon UTC, so it reads as 20 Nov from UTC-11 to UTC+11.
	want := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	s.True(want.Equal(*inv.PaidAt), "paid_at %s", inv.PaidAt)
	s.True(want.Equal(s.line(ctx, ember.ID).ValueDate))
	paid := s.payments(ctx)[0]
	s.True(paid.CreatedAt.Equal(lo.FromPtr(paid.SucceededAt)), "the payment succeeds when recorded, not on the value date: %s", paid.SucceededAt)
	s.Equal("2026-11-20", inv.PaidAt.In(time.FixedZone("PST", -8*3600)).Format("2006-01-02"), "the same date in a US timezone")
}

// The latest confirmation wins an alias: a payer confirmed for another customer moves its alias there.
func (s *PaymentMatchingSuite) TestALaterConfirmationMovesTheAlias() {
	ctx := s.GetContext()
	csv := "Date,Narration,Payer,Credit,Currency\n" +
		"2026-11-20,NEFT CR 1,Willow Media Pvt Ltd,6579.00,USD\n" +
		"2026-11-21,NEFT CR 2,Willow Media Pvt Ltd,6000.00,USD\n"
	done := s.importData(ctx, "moves.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Alias Bank"})
	_, err := s.matching.Confirm(ctx, done.Rows[0].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_willow"), Split: split(0, pays("inv_MOCK-OD-33-1", 6579))})
	s.Require().NoError(err)
	_, err = s.matching.Confirm(ctx, done.Rows[1].BankTransactionID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_orchid"), Split: split(0, pays("inv_MOCK-CH-15-1", 6000))})
	s.Require().NoError(err)

	aliases, err := s.matching.ListCustomerAliases(ctx, "", nil)
	s.Require().NoError(err)
	s.Require().Len(aliases.Items, 1)
	s.Equal("willow media", aliases.Items[0].Value)
	s.Equal("cust_orchid", aliases.Items[0].Customer.ID, "the correction is learned")
}

// Payment webhooks and invoice payment effects wait for the confirmation to commit; a rollback emits none.
func (s *PaymentMatchingSuite) TestARolledBackConfirmEmitsNoPaymentOrInvoiceEvents() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	delta := s.classifications(ctx)["DELTA FOODS"]
	params := s.serviceParams
	params.DB = hookDB{s.GetDB()}
	params.BankTransactionRepo = failingLines{s.GetStores().BankTransactionRepo}
	beforeInvoice := s.webhooks(types.WebhookEventInvoiceUpdatePayment)
	beforePayments := s.webhooks(types.WebhookEventPaymentCreated)

	_, err := NewPaymentMatchingService(params, nil).Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().ErrorContains(err, "forced failure", "the confirmation got as far as its last write")
	s.Len(lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == delta.ID }), 1,
		"its payments were written before the failure (the in-memory store keeps them)")
	s.Equal(beforeInvoice, s.webhooks(types.WebhookEventInvoiceUpdatePayment), "no invoice payment event from a rolled-back confirm")
	s.Equal(beforePayments, s.webhooks(types.WebhookEventPaymentCreated), "nor payment.created")

	// The in-memory stores keep the failed attempt's writes (they do not roll back), so the committed run confirms
	// another line: Granite, with the rest left not applied.
	params.BankTransactionRepo = s.GetStores().BankTransactionRepo
	granite := s.classifications(ctx)["GRANITE SYSTEMS INC"]
	_, err = NewPaymentMatchingService(params, nil).Confirm(ctx, granite.ID, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_granite"), Split: split(4000, pays("inv_MOCK-ND-22", 1000))})
	s.Require().NoError(err)
	s.Greater(s.webhooks(types.WebhookEventInvoiceUpdatePayment), beforeInvoice)
	s.Equal(beforePayments+1, s.webhooks(types.WebhookEventPaymentCreated), "payment.created for the invoice payment")
}

// A batch confirms only lines in the currency the person is looking at.
func (s *PaymentMatchingSuite) TestConfirmBatchKeepsToTheCurrency() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	inr, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{Currency: "INR", ReceivedFrom: lo.ToPtr(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))})
	s.Require().NoError(err)
	s.Zero(inr.Confirmed, "every exact match is in usd")
	s.Empty(s.payments(ctx))

	ember := s.classifications(ctx)["EMBER FOODS"]
	byID, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{IDs: []string{ember.ID}, Currency: "inr"})
	s.Require().NoError(err)
	s.Equal(1, byID.Skipped, "a listed line in another currency is skipped")

	params := s.serviceParams
	params.BankTransactionRepo = reclassifiedLines{s.GetStores().BankTransactionRepo}
	moved, err := NewPaymentMatchingService(params, nil).ConfirmBatch(ctx, dto.ConfirmBatchRequest{IDs: []string{ember.ID}})
	s.Require().NoError(err)
	s.Equal(1, moved.Skipped, "a line no longer an exact suggestion under its lock is skipped")
	s.Empty(s.payments(ctx))

	usd, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{Currency: "USD", ReceivedTo: lo.ToPtr(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))})
	s.Require().NoError(err)
	s.Equal(3, usd.Confirmed)
}

// A guess reserves no invoice: a payment by payer name and a later one naming the invoice both suggest it, and the named
// one is an exact match, not a double payment. Confirming one re-suggests the other, which now says the invoice is
// already paid and by which line; paying it again is a 409; undoing the confirmation suggests the invoice again.
func (s *PaymentMatchingSuite) TestConfirmRefreshesSuggestionsItDisplaced() {
	ctx := s.GetContext()
	together := s.importData(ctx, "maple.csv", []byte("Date,Narration,Txn ID,Credit,Currency\n"+
		"2026-11-12,IMPS CR MAPLE ENERGY PVT LTD,TXN-MAP-1,7035.00,USD\n"+
		"2026-11-26,NEFT CR MAPLE ENERGY MOCK-OD-46-1,TXN-MAP-2,7035.00,USD\n"), dto.PaymentImportRequest{BankAccountLabel: "Twins Bank"})
	guessed, named := s.line(ctx, together.Rows[0].BankTransactionID), s.line(ctx, together.Rows[1].BankTransactionID)
	s.Equal(types.MatchClassificationLikelyMatch, lo.FromPtr(guessed.Classification), "a by-name match suggests the invoice")
	s.Equal(types.MatchClassificationExactMatch, lo.FromPtr(named.Classification), "but does not hold it against a line naming it")
	s.Require().NotNil(named.SuggestedSplit)
	s.Equal("inv_MOCK-OD-46-1", named.SuggestedSplit.Lines[0].InvoiceID)
	_, err := s.matching.Confirm(ctx, named.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	s.Equal(types.MatchClassificationDoublePayment, lo.FromPtr(s.line(ctx, guessed.ID).Classification))
	_, err = s.matching.Reopen(ctx, named.ID, dto.BankTransactionReasonRequest{Reason: "wrong line"})
	s.Require().NoError(err)
	undone := s.line(ctx, guessed.ID)
	s.Require().NotNil(undone.SuggestedSplit, "undone, the guessed line takes the invoice again")
	s.Equal("inv_MOCK-OD-46-1", undone.SuggestedSplit.Lines[0].InvoiceID)
	s.Equal(types.MatchClassificationExactMatch, lo.FromPtr(s.line(ctx, named.ID).Classification))

	// The newer line imported first is suggested the invoice before the older one exists; the older one then is too.
	csv := "Date,Narration,Txn ID,Credit,Currency\n2026-11-26,IMPS CR JUNIPER ENERGY PVT LTD,TXN-JUN-2,7035.00,USD\n"
	second := s.importData(ctx, "twins-2.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Twins Bank"}).Rows[0].BankTransactionID
	csv = "Date,Narration,Txn ID,Credit,Currency\n2026-11-12,IMPS CR JUNIPER ENERGY PVT LTD,TXN-JUN-1,7035.00,USD\n"
	first := s.importData(ctx, "twins.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Twins Bank"}).Rows[0].BankTransactionID
	for _, id := range []string{first, second} {
		line := s.line(ctx, id)
		s.Require().Equal(types.MatchClassificationLikelyMatch, lo.FromPtr(line.Classification))
		s.Require().Equal("inv_MOCK-OD-45-1", line.SuggestedSplit.Lines[0].InvoiceID, "both suggest the one invoice")
	}

	_, err = s.matching.Confirm(ctx, second, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)

	displaced := s.line(ctx, first)
	s.Equal(types.MatchClassificationDoublePayment, lo.FromPtr(displaced.Classification))
	s.Equal("cust_juniper", lo.FromPtr(displaced.SuggestedCustomerID), "the line stays with the customer")
	s.Nil(displaced.SuggestedSplit, "and is suggested no invoice")
	s.Require().NotNil(displaced.MatchEvidence.DisplacedBy)
	s.Equal(second, displaced.MatchEvidence.DisplacedBy.BankTransactionID)
	s.Equal([]string{"inv_MOCK-OD-45-1"}, displaced.MatchEvidence.DisplacedBy.InvoiceIDs)
	s.Contains(displaced.MatchEvidence.Reasons[0], "MOCK-OD-45-1 already paid by the bank line of 26 Nov 2026")

	_, err = s.matching.Confirm(ctx, first, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_juniper"), Split: split(0, pays("inv_MOCK-OD-45-1", 7035))})
	s.True(ierr.IsVersionConflict(err), "paying an invoice more than it owes is a 409: %v", err)
	s.Contains(cerrors.FlattenHints(err), "Put no more on an invoice than it owes")
	batch, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{IDs: []string{first}})
	s.Require().NoError(err)
	s.Equal(1, batch.Skipped, "a batch leaves it for a person")

	_, err = s.matching.Reopen(ctx, second, dto.BankTransactionReasonRequest{Reason: "wrong line"})
	s.Require().NoError(err)
	again := s.line(ctx, first)
	s.Equal(types.MatchClassificationLikelyMatch, lo.FromPtr(again.Classification), "the invoice is open again")
	s.Require().NotNil(again.SuggestedSplit)
	s.Equal("inv_MOCK-OD-45-1", again.SuggestedSplit.Lines[0].InvoiceID)
	s.Nil(again.MatchEvidence.DisplacedBy)

	// A line that only named the invoices as candidates (ambiguous, no split) is refreshed too.
	iris := "Date,Narration,Txn ID,Credit,Currency\n" +
		"2026-11-18,WIRE IN IRIS ENERGY LLC REF MOCK-OD-44-2 MOCK-OD-44-3,TXN-IRIS-1,5000.00,USD\n" +
		"2026-11-20,WIRE IN IRIS ENERGY LLC REF MOCK-OD-44-2 MOCK-OD-44-3,TXN-IRIS-2,13657.00,USD\n"
	irisDone := s.importData(ctx, "iris.csv", []byte(iris), dto.PaymentImportRequest{BankAccountLabel: "Twins Bank"})
	ambiguous, pays := irisDone.Rows[0].BankTransactionID, irisDone.Rows[1].BankTransactionID
	s.Require().Equal(types.MatchClassificationAmbiguousMatch, lo.FromPtr(s.line(ctx, ambiguous).Classification))
	_, err = s.matching.Confirm(ctx, pays, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	refreshed := s.line(ctx, ambiguous)
	s.Equal(types.MatchClassificationDoublePayment, lo.FromPtr(refreshed.Classification))
	s.Require().NotNil(refreshed.MatchEvidence.DisplacedBy)
	s.ElementsMatch([]string{"inv_MOCK-OD-44-2", "inv_MOCK-OD-44-3"}, refreshed.MatchEvidence.DisplacedBy.InvoiceIDs)
}

// Taking a payment back off an invoice is refused once the invoice was voided or refunded, whatever the caller checked
// before it took the lock.
func (s *PaymentMatchingSuite) TestUnapplyPaymentRefusesAVoidedOrRefundedInvoice() {
	ctx := s.GetContext()
	invoices := service.NewInvoiceService(s.serviceParams)
	tests := []struct {
		name   string
		change func(inv *invoice.Invoice)
	}{
		{"voided", func(inv *invoice.Invoice) { inv.InvoiceStatus = types.InvoiceStatusVoided }},
		{"refunded", func(inv *invoice.Invoice) { inv.RefundedAmount = decimal.NewFromInt(100) }},
	}
	for i, tt := range tests {
		id := []string{"inv_MOCK-ND-22", "inv_MOCK-HD-9-1"}[i]
		inv := s.invoice(ctx, id)
		inv.AmountPaid, inv.AmountRemaining, inv.PaymentStatus = inv.AmountDue, decimal.Zero, types.PaymentStatusSucceeded
		tt.change(inv)
		s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))

		err := invoices.UnapplyPayment(ctx, id, inv.AmountDue)
		s.True(ierr.IsVersionConflict(err), "%s: %v", tt.name, err)
		s.True(s.invoice(ctx, id).AmountRemaining.IsZero(), "%s: the invoice is left as it was", tt.name)
	}
}

// countedInvoiceLists counts invoice list reads.
type countedInvoiceLists struct {
	invoice.Repository
	lists int
}

func (r *countedInvoiceLists) List(ctx context.Context, filter *types.InvoiceFilter) ([]*invoice.Invoice, error) {
	r.lists++
	return r.Repository.List(ctx, filter)
}

// An invoice finalized or voided asks to rematch its customer's lines; with no pending line nothing else is read.
func (s *PaymentMatchingSuite) TestReclassifyWithNothingPendingReadsNoInvoices() {
	ctx := s.GetContext()
	counted := &countedInvoiceLists{Repository: s.GetStores().InvoiceRepo}
	params := s.serviceParams
	params.InvoiceRepo = counted
	s.Require().NoError(NewPaymentMatchingService(params, nil).RematchCustomers(ctx, []string{"cust_ember"}))
	s.Zero(counted.lists)
}

// confirm-batch takes only the matcher's exact suggestion: a split a person saved is theirs to confirm.
func TestIsExactSuggestion(t *testing.T) {
	suggested := &types.BankTransactionSplit{Lines: []types.BankTransactionSplitLine{{InvoiceID: "inv_1", Amount: decimal.NewFromInt(100)}}}
	line := func(split *types.BankTransactionSplit) *bankline.BankTransaction {
		return &bankline.BankTransaction{
			ReconciliationStatus: types.BankTransactionStatusPending, Classification: lo.ToPtr(types.MatchClassificationExactMatch),
			Currency: "usd", SuggestedSplit: suggested, Split: split,
		}
	}
	s := &paymentMatchingService{}
	require.True(t, s.isExactSuggestion(line(nil), ""))
	require.False(t, s.isExactSuggestion(line(&types.BankTransactionSplit{WrittenOffAmount: decimal.NewFromInt(100)}), ""), "a person's write-off")
	require.False(t, s.isExactSuggestion(line(nil), "inr"), "another currency")
}

// A displacement read from a line's evidence holds only while the line that paid the invoices stays confirmed.
func TestDisplacedResultDropsAnUndoneDisplacement(t *testing.T) {
	displaced := &types.DisplacedBy{BankTransactionID: "btxn_payer", InvoiceIDs: []string{"inv_1"}}
	line := &bankline.BankTransaction{ID: "btxn_line", MatchEvidence: &types.MatchEvidence{DisplacedBy: displaced}}
	result := classifierResult{classification: types.MatchClassificationLikelyMatch, customerID: "cust_1"}
	s := &paymentMatchingService{}

	got, by := s.displacedResult(&classifyRun{lines: map[string]*bankline.BankTransaction{}}, line, result, nil)
	require.Equal(t, types.MatchClassificationDoublePayment, got.classification, "the payer is still confirmed")
	require.NotNil(t, by)

	pendingAgain := &classifyRun{lines: map[string]*bankline.BankTransaction{"btxn_payer": {ID: "btxn_payer"}}}
	got, by = s.displacedResult(pendingAgain, line, result, nil)
	require.Equal(t, types.MatchClassificationLikelyMatch, got.classification, "the payer was undone")
	require.Nil(t, by)
}

// Two pending lines are duplicates when everything the bank printed matches, its transaction key included.
func TestDuplicatesKeepTheBanksTransactionKey(t *testing.T) {
	line := func(id, key string) *bankline.BankTransaction {
		return &bankline.BankTransaction{ID: id, Currency: "usd", Amount: decimal.NewFromInt(500), ValueDate: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
			Narration: lo.ToPtr("NEFT CR ACME"), TransactionKey: lo.EmptyableToPtr(key)}
	}
	s := &paymentMatchingService{}
	require.Equal(t, map[string]string{"b": "a"}, s.duplicates([]*bankline.BankTransaction{line("a", ""), line("b", "")}))
	require.Empty(t, s.duplicates([]*bankline.BankTransaction{line("a", "TXN-1"), line("b", "TXN-2")}), "two payments the bank keyed apart")
}

// Once a confirmation or an undo commits, the request succeeds: a client hanging up or a failed read afterwards
// cannot turn a stored change into an error the person would retry.
func (s *PaymentMatchingSuite) TestCommittedChangesNeverReturnAnError() {
	s.importStatement(s.GetContext(), "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(s.GetContext())

	s.Run("the request is cancelled after the commit", func() {
		ctx, cancel := context.WithCancel(s.GetContext())
		defer cancel()
		failing := false
		params := s.serviceParams
		params.DB = committedThenDB{s.GetDB(), cancel}
		params.BankTransactionRepo = unreadableLines{s.GetStores().BankTransactionRepo, &failing}
		matching := NewPaymentMatchingService(params, nil)

		delta := got["DELTA FOODS"]
		confirmed, err := matching.Confirm(ctx, delta.ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusConfirmed, confirmed.ReconciliationStatus)
		s.Len(confirmed.Payments, 1, "the read after the commit still runs")

		ctx, cancel = context.WithCancel(s.GetContext())
		defer cancel()
		params.DB = committedThenDB{s.GetDB(), cancel}
		reopened, err := NewPaymentMatchingService(params, nil).Reopen(ctx, delta.ID, dto.BankTransactionReasonRequest{Reason: "wrong customer"})
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusPending, reopened.ReconciliationStatus)
	})

	s.Run("the read after the commit fails", func() {
		failing := false
		params := s.serviceParams
		params.DB = committedThenDB{s.GetDB(), func() { failing = true }}
		params.BankTransactionRepo = unreadableLines{s.GetStores().BankTransactionRepo, &failing}

		granite := got["GRANITE SYSTEMS INC"]
		confirmed, err := NewPaymentMatchingService(params, nil).Confirm(s.GetContext(), granite.ID,
			dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_granite"), Split: split(4000, pays("inv_MOCK-ND-22", 1000))})
		s.Require().NoError(err)
		s.Equal(granite.ID, confirmed.ID)
		s.Equal(types.BankTransactionStatusConfirmed, confirmed.ReconciliationStatus, "answered with the line as written")
		failing = false
		s.Equal(types.BankTransactionStatusConfirmed, s.line(s.GetContext(), granite.ID).ReconciliationStatus)
	})
}
