package billingjournal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type BillingJournalService interface {
	PostInvoice(ctx context.Context, inv *invoice.Invoice) error
	PostCreditNote(ctx context.Context, cn *creditnote.CreditNote) error
	PostPayment(ctx context.Context, p *payment.Payment) error
	PostRefund(ctx context.Context, r *refund.Refund) error
	Reconcile(ctx context.Context, since time.Time, scope domainJournal.Scope) error
}

// resolve is the source's timezone and the contract of its subscription, nil when it has none.
// It is not found for an archived subscription, whose sources are not posted yet.
func (s *billingJournalService) resolve(ctx context.Context, customerID string, subscriptionID *string) (*time.Location, *domainContract.Contract, error) {
	if subscriptionID == nil {
		c, err := s.customerRepo.Get(ctx, customerID)
		if err != nil {
			return nil, nil, err
		}
		return types.LoadTimezone(c.Timezone), nil, nil
	}

	sub, err := s.subRepo.Get(ctx, *subscriptionID)
	if err != nil {
		return nil, nil, err
	}
	c, err := s.contractRepo.GetBySubscriptionID(ctx, sub.ID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, nil, err
	}

	return types.LoadTimezone(sub.Timezone), c, nil
}

func (s *billingJournalService) pobFor(contractID string) func(context.Context, *invoice.InvoiceLineItem) (string, error) {
	if contractID == "" {
		return func(context.Context, *invoice.InvoiceLineItem) (string, error) { return "", nil }
	}
	return func(ctx context.Context, li *invoice.InvoiceLineItem) (string, error) {
		return s.pobService.POBIDForInvoiceLine(ctx, contractID, li)
	}
}

type billingJournalService struct {
	db             postgres.IClient
	journal        journalsvc.JournalService
	journalRepo    journalRepo.Repository
	pobService     pobsvc.PerformanceObligationService
	contractRepo   contractRepo.Repository
	subRepo        subscription.Repository
	customerRepo   customer.Repository
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	paymentRepo    payment.Repository
	refundRepo     refund.Repository
	taxAppliedRepo taxapplied.Repository
}

func NewBillingJournalService(
	db postgres.IClient,
	journal journalsvc.JournalService,
	journalRepo journalRepo.Repository,
	pobService pobsvc.PerformanceObligationService,
	contractRepo contractRepo.Repository,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	paymentRepo payment.Repository,
	refundRepo refund.Repository,
	taxAppliedRepo taxapplied.Repository,
) BillingJournalService {
	return &billingJournalService{
		db:             db,
		journal:        journal,
		journalRepo:    journalRepo,
		pobService:     pobService,
		contractRepo:   contractRepo,
		subRepo:        subRepo,
		customerRepo:   customerRepo,
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		paymentRepo:    paymentRepo,
		refundRepo:     refundRepo,
		taxAppliedRepo: taxAppliedRepo,
	}
}

func (s *billingJournalService) PostInvoice(ctx context.Context, inv *invoice.Invoice) error {
	if inv.FinalizedAt == nil {
		return nil
	}

	loc, c, err := s.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contractID := c.ID()

	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.lock(ctx, contractID, inv.ID); err != nil {
			return err
		}
		return s.postInvoice(ctx, inv, loc, contractID)
	})
}

func (s *billingJournalService) postInvoice(ctx context.Context, inv *invoice.Invoice, loc *time.Location, contractID string) error {
	revenuePostings, err := s.invoiceRevenuePostings(ctx, inv, s.pobFor(contractID))
	if err != nil {
		return err
	}

	entry := func(eventType types.JournalEventType, at time.Time, postings []domainJournal.Posting, reversalOf string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeInvoice, inv.ID).
			WithReversalOf(reversalOf).
			WithBusinessDate(utils.LocalDay(at, loc)).
			WithCustomerID(inv.CustomerID).
			WithContractID(contractID).
			WithCurrency(inv.Currency).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	finalizePostings := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: inv.Total.Neg()},
		{Account: types.LedgerAccountCustomerCredit, Amount: inv.TotalPrepaidCreditsApplied.Neg()},
	}, revenuePostings...)

	finalizeID, err := s.journal.Post(ctx, entry(types.JournalEventInvoiceFinalized, inv.BillingDate(), finalizePostings, ""))
	if err != nil {
		return err
	}

	if inv.InvoiceStatus != types.InvoiceStatusVoided || inv.VoidedAt == nil || finalizeID == "" {
		return nil
	}

	finalized, err := s.postingsOf(ctx, finalizeID)
	if err != nil {
		return err
	}
	// The void reverses the revenue side as it was posted; the receivable and the prepaid credits both go to receivable.
	finalizedRevenue := lo.Filter(finalized, func(p domainJournal.Posting, _ int) bool {
		prepaidCredits := p.Account == types.LedgerAccountCustomerCredit && p.Amount.IsNegative()
		return p.Account != types.LedgerAccountReceivable && !prepaidCredits
	})
	voidRevenuePostings, err := s.invoiceVoidRevenuePostings(ctx, inv.ID, utils.LocalDay(*inv.VoidedAt, loc), domainJournal.Reversed(finalizedRevenue))
	if err != nil {
		return err
	}
	void := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: inv.Total.Add(inv.TotalPrepaidCreditsApplied)},
	}, voidRevenuePostings...)

	_, err = s.journal.Post(ctx, entry(types.JournalEventInvoiceVoided, *inv.VoidedAt, void, finalizeID))
	return err
}

// invoiceVoidRevenuePostings splits contract POB deferred reversals into DeferredRevenue (up to available balance)
// and UnbilledReceivable (for any portion already recognized). Standalone lines always reverse DeferredRevenue in full.
// A POB's lines are netted first, so a credit line on the invoice does not escape the cap.
func (s *billingJournalService) invoiceVoidRevenuePostings(ctx context.Context, invoiceID string, voidDate time.Time, reversed []domainJournal.Posting) ([]domainJournal.Posting, error) {
	out := make([]domainJournal.Posting, 0, len(reversed))
	var pobIDs []string
	pobNet := map[string]decimal.Decimal{}
	pobProduct := map[string]string{}
	for _, p := range reversed {
		if p.Account != types.LedgerAccountDeferredRevenue || p.POBID == "" {
			out = append(out, p)
			continue
		}
		if _, ok := pobNet[p.POBID]; !ok {
			pobIDs = append(pobIDs, p.POBID)
		}
		pobNet[p.POBID] = pobNet[p.POBID].Add(p.Amount)
		pobProduct[p.POBID] = p.ProductID
	}

	for _, pobID := range pobIDs {
		net := pobNet[pobID]
		if !net.IsNegative() {
			if net.IsPositive() {
				out = append(out, domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: net, POBID: pobID, ProductID: pobProduct[pobID]})
			}
			continue
		}

		sums, err := s.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
			POBIDs:        []string{pobID},
			Accounts:      []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
			EntryStatuses: []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusFinalized},
		})
		if err != nil {
			return nil, err
		}
		balance := decimal.Zero
		for _, sum := range sums {
			if sum.BusinessDate.After(voidDate) {
				continue
			}
			if sum.EventType == types.JournalEventInvoiceVoided && sum.SourceEntityType == types.RevRecEntityTypeInvoice && sum.SourceEntityID == invoiceID {
				continue
			}
			balance = balance.Add(sum.Net)
		}

		amount := net.Neg()
		toDeferred := decimal.Min(amount, decimal.Max(balance, decimal.Zero))
		toUnbilled := amount.Sub(toDeferred)
		if toDeferred.IsPositive() {
			out = append(out, domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: toDeferred.Neg(), POBID: pobID, ProductID: pobProduct[pobID]})
		}
		if toUnbilled.IsPositive() {
			out = append(out, domainJournal.Posting{Account: types.LedgerAccountUnbilledReceivable, Amount: toUnbilled.Neg(), POBID: pobID, ProductID: pobProduct[pobID]})
		}
	}
	return out, nil
}

func (s *billingJournalService) invoiceRevenuePostings(ctx context.Context, inv *invoice.Invoice, pobFor func(context.Context, *invoice.InvoiceLineItem) (string, error)) ([]domainJournal.Posting, error) {
	nets, err := s.lineNets(ctx, inv)
	if err != nil {
		return nil, err
	}

	postings := []domainJournal.Posting{{Account: types.LedgerAccountTaxPayable, Amount: inv.TotalTax}}
	for _, li := range inv.LineItems {
		p := domainJournal.Posting{Account: types.LedgerAccountRevenue, Amount: nets[li.ID]}

		switch {
		case inv.Metadata["wallet_transaction_id"] != "":
			p.Account = types.LedgerAccountCustomerCredit
		case lo.FromPtr(li.SubscriptionLineItemID) != "":
			pobID, err := pobFor(ctx, li)
			if err != nil {
				return nil, err
			}

			p.Account, p.POBID = types.LedgerAccountDeferredRevenue, pobID
		}

		if p.Account != types.LedgerAccountCustomerCredit {
			p.ProductID = lo.FromPtr(li.ProductID)
			// A POB already says which line it is; outside one the invoice line does.
			if p.POBID == "" {
				p.InvoiceLineItemID = li.ID
			}
		}

		postings = append(postings, p)
	}

	return postings, nil
}

func (s *billingJournalService) lineNets(ctx context.Context, inv *invoice.Invoice) (map[string]decimal.Decimal, error) {
	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeInvoice
	taxFilter.EntityIDs = []string{inv.ID}
	taxes, err := s.taxAppliedRepo.List(ctx, taxFilter)
	if err != nil {
		return nil, err
	}
	return inv.LineNets(taxes), nil
}

func (s *billingJournalService) PostCreditNote(ctx context.Context, cn *creditnote.CreditNote) error {
	if cn.FinalizedAt == nil {
		return nil
	}

	loc, c, err := s.resolve(ctx, cn.CustomerID, cn.SubscriptionID)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contractID := c.ID()

	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.lock(ctx, contractID, cn.InvoiceID); err != nil {
			return err
		}
		return s.postCreditNote(ctx, cn, loc, contractID)
	})
}

func (s *billingJournalService) postCreditNote(ctx context.Context, cn *creditnote.CreditNote, loc *time.Location, contractID string) error {
	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeCreditNote
	taxFilter.EntityIDs = []string{cn.ID}
	taxes, err := s.taxAppliedRepo.List(ctx, taxFilter)
	if err != nil {
		return err
	}
	tax := decimal.Zero
	for _, t := range taxes {
		tax = tax.Add(t.TaxAmount)
	}

	// The allocation reads the invoice's deferred balance, so its entries must exist first.
	inv, err := s.invoiceRepo.Get(ctx, cn.InvoiceID)
	if err != nil {
		return err
	}
	if inv.FinalizedAt != nil {
		if err := s.postInvoice(ctx, inv, loc, contractID); err != nil {
			return err
		}
	}

	businessDate := utils.LocalDay(*cn.FinalizedAt, loc)
	revenuePostings, err := s.creditNoteRevenuePostings(ctx, cn, inv, cn.TotalAmount.Sub(tax), businessDate, s.pobFor(contractID))
	if err != nil {
		return err
	}

	entry := func(eventType types.JournalEventType, at time.Time, postings []domainJournal.Posting, reversalOf string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypeCreditNote, cn.ID).
			WithReversalOf(reversalOf).
			WithBusinessDate(utils.LocalDay(at, loc)).
			WithCustomerID(cn.CustomerID).
			WithContractID(contractID).
			WithCurrency(cn.Currency).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	finalizePostings := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: cn.TotalAmount},
		{Account: types.LedgerAccountTaxPayable, Amount: tax.Neg()},
	}, revenuePostings...)

	finalizeID, err := s.journal.Post(ctx, entry(types.JournalEventCreditNoteFinalized, *cn.FinalizedAt, finalizePostings, ""))
	if err != nil {
		return err
	}

	if cn.CreditNoteStatus != types.CreditNoteStatusVoided || cn.VoidedAt == nil || finalizeID == "" {
		return nil
	}

	// The void reverses the entry as it was posted; balances read now may split it differently.
	finalized, err := s.postingsOf(ctx, finalizeID)
	if err != nil {
		return err
	}
	_, err = s.journal.Post(ctx, entry(types.JournalEventCreditNoteVoided, *cn.VoidedAt, domainJournal.Reversed(finalized), finalizeID))
	return err
}

// lock takes the recognizer's lock on the contract, or on the standalone invoice, so posts that read a deferred balance
// see each other's writes and recognition's.
func (s *billingJournalService) lock(ctx context.Context, contractID, invoiceID string) error {
	key := domainJournal.InvoiceLockKey(invoiceID)
	if contractID != "" {
		key = domainJournal.ContractLockKey(contractID)
	}
	return s.db.LockWithWait(ctx, postgres.LockRequest{Key: key})
}

func (s *billingJournalService) postingsOf(ctx context.Context, entryID string) ([]domainJournal.Posting, error) {
	e, err := s.journalRepo.Get(ctx, entryID)
	if err != nil {
		return nil, err
	}
	return lo.Map(e.Lines(), func(l *domainJournal.Line, _ int) domainJournal.Posting {
		return domainJournal.Posting{
			Account:           l.Account(),
			Amount:            l.Net(),
			POBID:             l.POBID(),
			ProductID:         l.ProductID(),
			InvoiceLineItemID: l.InvoiceLineItemID(),
		}
	}), nil
}

// creditNoteRevenuePostings debits DeferredRevenue up to available deferred balance, overflowing any remainder to ContraRevenue.
func (s *billingJournalService) creditNoteRevenuePostings(
	ctx context.Context,
	cn *creditnote.CreditNote,
	inv *invoice.Invoice,
	net decimal.Decimal,
	asOfDate time.Time,
	pobFor func(context.Context, *invoice.InvoiceLineItem) (string, error),
) ([]domainJournal.Posting, error) {
	invoiceLines := lo.KeyBy(inv.LineItems, func(li *invoice.InvoiceLineItem) string { return li.ID })

	amounts := utils.AllocateProRata(lo.SliceToMap(cn.LineItems, func(li *creditnote.CreditNoteLineItem) (string, decimal.Decimal) {
		return li.ID, li.Amount
	}), net, types.GetCurrencyPrecision(cn.Currency))

	pobDeferred := map[string]decimal.Decimal{}
	var lineDeferred map[string]decimal.Decimal
	perLine := false

	postings := make([]domainJournal.Posting, 0, len(cn.LineItems))
	for _, li := range cn.LineItems {
		invLine := invoiceLines[li.InvoiceLineItemID]
		pobID, err := pobFor(ctx, invLine)
		if err != nil {
			return nil, err
		}

		productID := ""
		if invLine != nil {
			productID = lo.FromPtr(invLine.ProductID)
		}

		lineNet := amounts[li.ID]
		avail := decimal.Zero
		if pobID == "" && lineDeferred == nil {
			lineDeferred, perLine, err = s.deferredBalancesForInvoice(ctx, inv.ID, asOfDate, cn.ID)
			if err != nil {
				return nil, err
			}
		}
		// The invoice line a posting with no POB belongs to; empty on an invoice whose entries carry none.
		lineID := ""
		if pobID == "" && perLine && invLine != nil {
			lineID = invLine.ID
		}

		switch {
		case pobID != "":
			if _, ok := pobDeferred[pobID]; !ok {
				bal, err := s.deferredBalanceForPOB(ctx, pobID, asOfDate, cn.ID)
				if err != nil {
					return nil, err
				}
				pobDeferred[pobID] = bal
			}
			avail = pobDeferred[pobID]
		case invLine != nil && lo.FromPtr(invLine.SubscriptionLineItemID) != "":
			avail = lineDeferred[lineID]
		}

		toDeferred := decimal.Min(lineNet, decimal.Max(avail, decimal.Zero))
		toContra := lineNet.Sub(toDeferred)

		if pobID != "" {
			pobDeferred[pobID] = pobDeferred[pobID].Sub(toDeferred)
		} else {
			lineDeferred[lineID] = lineDeferred[lineID].Sub(toDeferred)
		}

		if toDeferred.IsPositive() {
			postings = append(postings, domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: toDeferred.Neg(), POBID: pobID, ProductID: productID, InvoiceLineItemID: lineID})
		}
		if toContra.IsPositive() {
			postings = append(postings, domainJournal.Posting{Account: types.LedgerAccountContraRevenue, Amount: toContra.Neg(), POBID: pobID, ProductID: productID, InvoiceLineItemID: lineID})
		}
	}
	return postings, nil
}

func (s *billingJournalService) deferredBalanceForPOB(ctx context.Context, pobID string, asOfDate time.Time, excludeCNID string) (decimal.Decimal, error) {
	sums, err := s.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		POBIDs:        []string{pobID},
		Accounts:      []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
		EntryStatuses: []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusFinalized},
	})
	if err != nil {
		return decimal.Zero, err
	}
	return sumDeferred(sums, asOfDate, excludeCNID), nil
}

// deferredBalancesForInvoice is the deferred revenue left on each invoice line, read once for the credit note. perLine
// is false for an invoice whose entries name no invoice line: its whole balance is then under the empty key.
func (s *billingJournalService) deferredBalancesForInvoice(ctx context.Context, invoiceID string, asOfDate time.Time, excludeCNID string) (map[string]decimal.Decimal, bool, error) {
	sums, err := s.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		SourceEntityType: types.RevRecEntityTypeInvoice,
		SourceEntityIDs:  []string{invoiceID},
		Accounts:         []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue, types.LedgerAccountRevenue},
		EntryStatuses:    []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusFinalized},
	})
	if err != nil {
		return nil, false, err
	}

	// A one-off line posts straight to revenue, so an invoice of only those names its lines there; only deferred is a balance.
	perLine := lo.SomeBy(sums, func(sum *journalRepo.EntryLineSum) bool { return sum.InvoiceLineItemID != "" })
	sums = lo.Filter(sums, func(sum *journalRepo.EntryLineSum, _ int) bool {
		return sum.Account == types.LedgerAccountDeferredRevenue
	})

	cnFilter := types.NewNoLimitCreditNoteFilter()
	cnFilter.InvoiceID = invoiceID
	cns, err := s.creditNoteRepo.List(ctx, cnFilter)
	if err != nil {
		return nil, false, err
	}
	otherCNIDs := lo.FilterMap(cns, func(c *creditnote.CreditNote, _ int) (string, bool) {
		return c.ID, c.ID != excludeCNID
	})
	if len(otherCNIDs) > 0 {
		cnSums, err := s.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
			SourceEntityType: types.RevRecEntityTypeCreditNote,
			SourceEntityIDs:  otherCNIDs,
			Accounts:         []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
			EntryStatuses:    []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusFinalized},
		})
		if err != nil {
			return nil, false, err
		}
		sums = append(sums, cnSums...)
	}

	byLine := lo.GroupBy(sums, func(sum *journalRepo.EntryLineSum) string { return sum.InvoiceLineItemID })
	return lo.MapValues(byLine, func(lineSums []*journalRepo.EntryLineSum, _ string) decimal.Decimal {
		return sumDeferred(lineSums, asOfDate, excludeCNID)
	}), perLine, nil
}

// sumDeferred counts every other credit note whatever its date: credit notes are never reposted, so one dated later
// has already consumed its share of the balance.
func sumDeferred(sums []*journalRepo.EntryLineSum, asOfDate time.Time, excludeCNID string) decimal.Decimal {
	total := decimal.Zero
	for _, sum := range sums {
		isCreditNote := sum.SourceEntityType == types.RevRecEntityTypeCreditNote
		if sum.BusinessDate.After(asOfDate) && !isCreditNote {
			continue
		}
		if excludeCNID != "" && isCreditNote && sum.SourceEntityID == excludeCNID {
			continue
		}
		total = total.Add(sum.Net)
	}
	return total
}

func (s *billingJournalService) PostPayment(ctx context.Context, p *payment.Payment) error {
	if p.DestinationType != types.PaymentDestinationTypeInvoice || p.SucceededAt == nil {
		return nil
	}

	inv, err := s.invoiceRepo.Get(ctx, p.DestinationID)
	if err != nil {
		return err
	}
	loc, c, err := s.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contractID := c.ID()

	entry := func(eventType types.JournalEventType, at time.Time, postings []domainJournal.Posting, reversalOf string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypePayment, p.ID).
			WithReversalOf(reversalOf).
			WithBusinessDate(utils.LocalDay(at, loc)).
			WithCustomerID(inv.CustomerID).
			WithContractID(contractID).
			WithCurrency(p.Currency).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	debit := lo.Ternary(p.PaymentMethodType == types.PaymentMethodTypeCredits, types.LedgerAccountCustomerCredit, types.LedgerAccountCash)
	succeededPostings := []domainJournal.Posting{
		{Account: debit, Amount: p.Amount.Neg()},
		{Account: types.LedgerAccountReceivable, Amount: p.Amount},
	}

	succeededID, err := s.journal.Post(ctx, entry(types.JournalEventPaymentSucceeded, *p.SucceededAt, succeededPostings, ""))
	if err != nil {
		return err
	}

	reversedAt := lo.CoalesceOrEmpty(p.RefundedAt, p.VoidedAt)
	if (p.PaymentStatus != types.PaymentStatusRefunded && p.PaymentStatus != types.PaymentStatusVoided) || reversedAt == nil {
		return nil
	}

	_, err = s.journal.Post(ctx, entry(types.JournalEventPaymentReversed, *reversedAt, domainJournal.Reversed(succeededPostings), succeededID))
	return err
}

func (s *billingJournalService) PostRefund(ctx context.Context, r *refund.Refund) error {
	if !r.IsSettled() || r.SucceededAt == nil {
		return nil
	}

	inv, err := s.invoiceRepo.Get(ctx, r.InvoiceID)
	if err != nil {
		return err
	}
	loc, c, err := s.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contractID := c.ID()

	credit := lo.Ternary(r.RefundDestination == types.RefundDestinationWallet, types.LedgerAccountCustomerCredit, types.LedgerAccountCash)
	postings := []domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: r.SettledAmount.Neg()},
		{Account: credit, Amount: r.SettledAmount},
	}

	_, err = s.journal.Post(ctx, domainJournal.NewBuilder(nil).
		WithEventType(types.JournalEventRefundSucceeded).
		WithSource(types.RevRecEntityTypeRefund, r.ID).
		WithBusinessDate(utils.LocalDay(*r.SucceededAt, loc)).
		WithCustomerID(inv.CustomerID).
		WithContractID(contractID).
		WithCurrency(r.Currency).
		WithEntryStatus(types.JournalEntryStatusDraft).
		WithLines(domainJournal.LinesFrom(postings)).
		Build())
	return err
}

// Reconcile posts missed billing entries since `since`; a scoped run reconciles only the contract's subscriptions' or
// the customer's invoices and credit notes, so unrelated failures do not fail it. Credit notes replay in finalization
// order, since each one's split between deferred and contra revenue depends on the ones before it.
func (s *billingJournalService) Reconcile(ctx context.Context, since time.Time, scope domainJournal.Scope) error {
	reconcile := func(f *types.InvoiceFilter) error {
		return postChanged(func(page *types.QueryFilter) ([]*invoice.Invoice, error) {
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.invoiceRepo.List(ctx, f)
		}, func(inv *invoice.Invoice) error { return sourceError("invoice", inv.ID, s.PostInvoice(ctx, inv)) })
	}
	reconcileCreditNotes := func(inScope func(*creditnote.CreditNote) bool) error {
		return postChanged(func(page *types.QueryFilter) ([]*creditnote.CreditNote, error) {
			f := types.NewNoLimitCreditNoteFilter()
			page.Sort, page.Order = lo.ToPtr("finalized_at"), lo.ToPtr("asc")
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.creditNoteRepo.List(ctx, f)
		}, func(cn *creditnote.CreditNote) error {
			if !inScope(cn) {
				return nil
			}
			return sourceError("credit note", cn.ID, s.PostCreditNote(ctx, cn))
		})
	}

	if scope.ContractID != "" {
		associations, err := s.contractRepo.ListAssociations(ctx, scope.ContractID)
		if err != nil {
			return err
		}
		var errs []error
		subscriptionIDs := map[string]bool{}
		for _, a := range associations {
			f := types.NewNoLimitInvoiceFilter()
			f.SubscriptionID = a.EntityID()
			subscriptionIDs[a.EntityID()] = true
			errs = append(errs, reconcile(f))
		}
		errs = append(errs, reconcileCreditNotes(func(cn *creditnote.CreditNote) bool {
			return subscriptionIDs[lo.FromPtr(cn.SubscriptionID)]
		}))
		return errors.Join(errs...)
	}
	if scope.CustomerID != "" {
		f := types.NewNoLimitInvoiceFilter()
		f.CustomerID = scope.CustomerID
		return errors.Join(
			reconcile(f),
			reconcileCreditNotes(func(cn *creditnote.CreditNote) bool { return cn.CustomerID == scope.CustomerID }),
		)
	}

	return errors.Join(
		postChanged(func(page *types.QueryFilter) ([]*invoice.Invoice, error) {
			f := types.NewNoLimitInvoiceFilter()
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.invoiceRepo.List(ctx, f)
		}, func(inv *invoice.Invoice) error { return sourceError("invoice", inv.ID, s.PostInvoice(ctx, inv)) }),

		reconcileCreditNotes(func(*creditnote.CreditNote) bool { return true }),

		postChanged(func(page *types.QueryFilter) ([]*payment.Payment, error) {
			f := types.NewNoLimitPaymentFilter()
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.paymentRepo.List(ctx, f)
		}, func(p *payment.Payment) error { return sourceError("payment", p.ID, s.PostPayment(ctx, p)) }),

		postChanged(func(page *types.QueryFilter) ([]*refund.Refund, error) {
			f := types.NewNoLimitRefundFilter()
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.refundRepo.List(ctx, f)
		}, func(r *refund.Refund) error { return sourceError("refund", r.ID, s.PostRefund(ctx, r)) }),
	)
}

func postChanged[T any](list func(page *types.QueryFilter) ([]T, error), post func(T) error) error {
	const pageSize = 500
	var errs []error
	for offset := 0; ; offset += pageSize {
		page := types.NewDefaultQueryFilter()
		page.Limit, page.Offset = lo.ToPtr(pageSize), lo.ToPtr(offset)
		sources, err := list(page)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, src := range sources {
			errs = append(errs, post(src))
		}
		if len(sources) < pageSize {
			return errors.Join(errs...)
		}
	}
}

func sourceError(kind, id string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s %s: %w: %w", kind, id, domainJournal.ErrUnitFailed, err)
}
