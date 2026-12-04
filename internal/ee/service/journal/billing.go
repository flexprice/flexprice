package journal

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/ee/service/recognition"
	ierr "github.com/flexprice/flexprice/internal/errors"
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
	Reconcile(ctx context.Context, since time.Time, scope recognition.Scope) error
}

type subledger struct {
	journalRepo   journalRepo.Repository
	periodService accountingperiodsvc.AccountingPeriodService
}

func (l subledger) post(ctx context.Context, e *domainJournal.Entry) (string, error) {
	if len(e.Lines()) == 0 {
		return "", nil
	}
	if err := domainJournal.ValidateEntry(e.Lines()); err != nil {
		return "", err
	}

	period, err := l.periodService.PeriodFor(ctx, e.BusinessDate())
	if err != nil {
		return "", err
	}

	b := domainJournal.NewBuilder(e).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
		WithAccountingPeriodID(period.ID()).
		WithLines(lo.Map(e.Lines(), func(line *domainJournal.Line, _ int) *domainJournal.Line {
			return domainJournal.NewLineBuilder(line).WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).Build()
		})).
		WithCreatedAt(clock.Now())
	if e.EventType() != types.JournalEventRevenueEarned && e.EventType() != types.JournalEventRevenueOffset {
		b = b.WithIdempotencyKey(string(e.EventType()) + ":" + e.SourceEntityID())
	}

	entry := b.Build()
	err = l.journalRepo.CreateWithLines(ctx, entry)
	if ierr.IsAlreadyExists(err) {
		return l.journalRepo.GetIDByIdempotencyKey(ctx, entry.IdempotencyKey())
	}
	if err != nil {
		return "", err
	}

	return entry.ID(), nil
}

func (l subledger) postBatch(ctx context.Context, entries []*domainJournal.Entry) error {
	for _, e := range entries {
		if _, err := l.post(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

type sourceResolver struct {
	subRepo      subscription.Repository
	customerRepo customer.Repository
	contractRepo contractRepo.Repository
	pobService   pobsvc.PerformanceObligationService
}

func (r sourceResolver) resolve(ctx context.Context, customerID string, subscriptionID *string) (*time.Location, string, error) {
	if subscriptionID == nil {
		c, err := r.customerRepo.Get(ctx, customerID)
		if err != nil {
			return nil, "", err
		}
		return types.LoadTimezone(c.Timezone), "", nil
	}

	sub, err := r.subRepo.Get(ctx, *subscriptionID)
	if err != nil {
		return nil, "", err
	}
	c, err := r.contractRepo.GetBySubscriptionID(ctx, sub.ID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, "", err
	}

	return types.LoadTimezone(sub.Timezone), c.ID(), nil
}

func (r sourceResolver) pobFor(contractID string) func(context.Context, *invoice.InvoiceLineItem) (string, error) {
	if contractID == "" {
		return func(context.Context, *invoice.InvoiceLineItem) (string, error) { return "", nil }
	}
	return func(ctx context.Context, li *invoice.InvoiceLineItem) (string, error) {
		return r.pobService.POBIDForInvoiceLine(ctx, contractID, li)
	}
}

type billingJournalService struct {
	ledger         subledger
	resolver       sourceResolver
	contractRepo   contractRepo.Repository
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	paymentRepo    payment.Repository
	refundRepo     refund.Repository
	taxAppliedRepo taxapplied.Repository
}

func NewBillingJournalService(
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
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
		ledger: subledger{journalRepo: journalRepo, periodService: periodService},
		resolver: sourceResolver{
			subRepo:      subRepo,
			customerRepo: customerRepo,
			contractRepo: contractRepo,
			pobService:   pobService,
		},
		contractRepo:   contractRepo,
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

	loc, contractID, err := s.resolver.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if err != nil {
		return err
	}

	revenuePostings, err := s.invoiceRevenuePostings(ctx, inv, s.resolver.pobFor(contractID))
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
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	finalizePostings := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: inv.Total.Neg()},
		{Account: types.LedgerAccountCustomerCredit, Amount: inv.TotalPrepaidCreditsApplied.Neg()},
	}, revenuePostings...)

	finalizeID, err := s.ledger.post(ctx, entry(types.JournalEventInvoiceFinalized, lo.FromPtrOr(inv.IssueDate, *inv.FinalizedAt), finalizePostings, ""))
	if err != nil {
		return err
	}

	if inv.InvoiceStatus != types.InvoiceStatusVoided || inv.VoidedAt == nil {
		return nil
	}

	reversed, err := s.voidRevenuePostings(ctx, revenuePostings, utils.LocalDay(*inv.VoidedAt, loc))
	if err != nil {
		return err
	}
	void := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: inv.Total.Add(inv.TotalPrepaidCreditsApplied)},
	}, reversed...)

	_, err = s.ledger.post(ctx, entry(types.JournalEventInvoiceVoided, *inv.VoidedAt, void, finalizeID))
	return err
}

// voidRevenuePostings reverses an invoice's revenue postings. A POB's deferred is taken back only up to what it still
// holds on the void day; the rest was earned and is no longer billed, so it moves to unbilled.
// e.g. 30 billed to deferred and all of it earned: Dr unbilled 30 rather than Dr deferred 30.
func (s *billingJournalService) voidRevenuePostings(ctx context.Context, revenuePostings []domainJournal.Posting, voidDay time.Time) ([]domainJournal.Posting, error) {
	pobIDs := lo.Uniq(lo.FilterMap(revenuePostings, func(p domainJournal.Posting, _ int) (string, bool) {
		return p.POBID, p.Account == types.LedgerAccountDeferredRevenue && p.POBID != ""
	}))
	deferred := make(map[string]decimal.Decimal, len(pobIDs))
	if len(pobIDs) > 0 {
		entries, err := s.ledger.journalRepo.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), POBIDs: pobIDs})
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.BusinessDate().After(voidDay) {
				continue
			}
			for _, l := range e.Lines() {
				if l.Account() == types.LedgerAccountDeferredRevenue && l.POBID() != "" {
					deferred[l.POBID()] = deferred[l.POBID()].Add(l.Net())
				}
			}
		}
	}

	var out []domainJournal.Posting
	for _, p := range domainJournal.Reversed(revenuePostings) {
		if p.Account != types.LedgerAccountDeferredRevenue || p.POBID == "" || !p.Amount.IsNegative() {
			out = append(out, p)
			continue
		}
		fromDeferred := decimal.Min(p.Amount.Neg(), decimal.Max(deferred[p.POBID], decimal.Zero))
		deferred[p.POBID] = deferred[p.POBID].Sub(fromDeferred)
		out = append(out,
			domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: fromDeferred.Neg(), POBID: p.POBID},
			domainJournal.Posting{Account: types.LedgerAccountUnbilledReceivable, Amount: p.Amount.Add(fromDeferred), POBID: p.POBID},
		)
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

	loc, contractID, err := s.resolver.resolve(ctx, cn.CustomerID, cn.SubscriptionID)
	if err != nil {
		return err
	}

	contraPostings, err := s.creditNoteContraPostings(ctx, cn, cn.TotalAmount.Sub(tax), s.resolver.pobFor(contractID))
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
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	finalizePostings := append([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: cn.TotalAmount},
		{Account: types.LedgerAccountTaxPayable, Amount: tax.Neg()},
	}, contraPostings...)

	finalizeID, err := s.ledger.post(ctx, entry(types.JournalEventCreditNoteFinalized, *cn.FinalizedAt, finalizePostings, ""))
	if err != nil {
		return err
	}

	if cn.CreditNoteStatus != types.CreditNoteStatusVoided || cn.VoidedAt == nil {
		return nil
	}

	_, err = s.ledger.post(ctx, entry(types.JournalEventCreditNoteVoided, *cn.VoidedAt, domainJournal.Reversed(finalizePostings), finalizeID))
	return err
}

func (s *billingJournalService) creditNoteContraPostings(ctx context.Context, cn *creditnote.CreditNote, net decimal.Decimal, pobFor func(context.Context, *invoice.InvoiceLineItem) (string, error)) ([]domainJournal.Posting, error) {
	inv, err := s.invoiceRepo.Get(ctx, cn.InvoiceID)
	if err != nil {
		return nil, err
	}
	invoiceLines := lo.KeyBy(inv.LineItems, func(li *invoice.InvoiceLineItem) string { return li.ID })

	amounts := utils.AllocateProRata(lo.SliceToMap(cn.LineItems, func(li *creditnote.CreditNoteLineItem) (string, decimal.Decimal) {
		return li.ID, li.Amount
	}), net, types.GetCurrencyPrecision(cn.Currency))

	postings := make([]domainJournal.Posting, 0, len(cn.LineItems))
	for _, li := range cn.LineItems {
		pobID, err := pobFor(ctx, invoiceLines[li.InvoiceLineItemID])
		if err != nil {
			return nil, err
		}
		postings = append(postings, domainJournal.Posting{Account: types.LedgerAccountContraRevenue, Amount: amounts[li.ID].Neg(), POBID: pobID})
	}
	return postings, nil
}

func (s *billingJournalService) PostPayment(ctx context.Context, p *payment.Payment) error {
	if p.DestinationType != types.PaymentDestinationTypeInvoice || p.SucceededAt == nil {
		return nil
	}

	inv, err := s.invoiceRepo.Get(ctx, p.DestinationID)
	if err != nil {
		return err
	}
	loc, contractID, err := s.resolver.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if err != nil {
		return err
	}

	entry := func(eventType types.JournalEventType, at time.Time, postings []domainJournal.Posting, reversalOf string) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypePayment, p.ID).
			WithReversalOf(reversalOf).
			WithBusinessDate(utils.LocalDay(at, loc)).
			WithCustomerID(inv.CustomerID).
			WithContractID(contractID).
			WithCurrency(p.Currency).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
	}

	debit := lo.Ternary(p.PaymentMethodType == types.PaymentMethodTypeCredits, types.LedgerAccountCustomerCredit, types.LedgerAccountCash)
	succeededPostings := []domainJournal.Posting{
		{Account: debit, Amount: p.Amount.Neg()},
		{Account: types.LedgerAccountReceivable, Amount: p.Amount},
	}

	succeededID, err := s.ledger.post(ctx, entry(types.JournalEventPaymentSucceeded, *p.SucceededAt, succeededPostings, ""))
	if err != nil {
		return err
	}

	reversedAt := lo.CoalesceOrEmpty(p.RefundedAt, p.VoidedAt)
	if (p.PaymentStatus != types.PaymentStatusRefunded && p.PaymentStatus != types.PaymentStatusVoided) || reversedAt == nil {
		return nil
	}

	_, err = s.ledger.post(ctx, entry(types.JournalEventPaymentReversed, *reversedAt, domainJournal.Reversed(succeededPostings), succeededID))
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
	loc, contractID, err := s.resolver.resolve(ctx, inv.CustomerID, inv.SubscriptionID)
	if err != nil {
		return err
	}

	credit := lo.Ternary(r.RefundDestination == types.RefundDestinationWallet, types.LedgerAccountCustomerCredit, types.LedgerAccountCash)
	postings := []domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: r.SettledAmount.Neg()},
		{Account: credit, Amount: r.SettledAmount},
	}

	_, err = s.ledger.post(ctx, domainJournal.NewBuilder(nil).
		WithEventType(types.JournalEventRefundSucceeded).
		WithSource(types.RevRecEntityTypeRefund, r.ID).
		WithBusinessDate(utils.LocalDay(*r.SucceededAt, loc)).
		WithCustomerID(inv.CustomerID).
		WithContractID(contractID).
		WithCurrency(r.Currency).
		WithLines(domainJournal.LinesFrom(postings)).
		Build())
	return err
}

// Reconcile posts missed billing entries since `since`; when scope is set, only that customer's
// (or contract's customer's) invoices are reconciled so unrelated failures do not fail the run.
func (s *billingJournalService) Reconcile(ctx context.Context, since time.Time, scope recognition.Scope) error {
	if scope != (recognition.Scope{}) {
		customerID := scope.CustomerID
		if scope.ContractID != "" {
			c, err := s.contractRepo.GetByID(ctx, scope.ContractID)
			if err != nil {
				return err
			}
			customerID = c.CustomerID()
		}
		if customerID == "" {
			return nil
		}
		return postChanged(func(page *types.QueryFilter) ([]*invoice.Invoice, error) {
			f := types.NewNoLimitInvoiceFilter()
			f.QueryFilter, f.UpdatedAtGTE, f.CustomerID = page, &since, customerID
			return s.invoiceRepo.List(ctx, f)
		}, func(inv *invoice.Invoice) error { return sourceError("invoice", inv.ID, s.PostInvoice(ctx, inv)) })
	}

	return errors.Join(
		postChanged(func(page *types.QueryFilter) ([]*invoice.Invoice, error) {
			f := types.NewNoLimitInvoiceFilter()
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.invoiceRepo.List(ctx, f)
		}, func(inv *invoice.Invoice) error { return sourceError("invoice", inv.ID, s.PostInvoice(ctx, inv)) }),

		postChanged(func(page *types.QueryFilter) ([]*creditnote.CreditNote, error) {
			f := types.NewNoLimitCreditNoteFilter()
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.creditNoteRepo.List(ctx, f)
		}, func(cn *creditnote.CreditNote) error {
			return sourceError("credit note", cn.ID, s.PostCreditNote(ctx, cn))
		}),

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
