// Package billing is where accounting reads its documents from.
package billing

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// subscriptionIDsPerQuery bounds the IDs one query binds, well under Postgres's 65,535 parameters.
const subscriptionIDsPerQuery = 5000

type BillingAccountingService interface {
	// Load reads the events' documents by ID; a draft, or a document of an archived subscription, is left out.
	// failed is the documents that cannot be posted, by ID. e.g. a contract line with no performance obligation.
	Load(ctx context.Context, events []domainAccounting.Event) (documents map[string]domainAccounting.Document, failed map[string]error, err error)
	// EventsSince is the events of every document in the scope changed since `since`; zero is every document.
	EventsSince(ctx context.Context, since time.Time, scope domainJournal.Scope) ([]domainAccounting.Event, error)
	// RevenueDocuments is a contract's invoices, or one invoice outside a contract, with their credit notes, as Load reads them.
	RevenueDocuments(ctx context.Context, scope domainJournal.Scope) ([]domainAccounting.Invoice, []domainAccounting.CreditNote, error)
	// StandaloneInvoices is the subscription invoices any of the filters match whose subscription has no contract, without lines.
	StandaloneInvoices(ctx context.Context, filters ...*types.InvoiceFilter) ([]*invoice.Invoice, error)
}

type billingAccountingService struct {
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	paymentRepo    payment.Repository
	refundRepo     refund.Repository
	taxAppliedRepo taxapplied.Repository
	subRepo        subscription.Repository
	customerRepo   customer.Repository
	contractRepo   contractRepo.Repository
	pobService     pobsvc.PerformanceObligationService
}

func NewBillingAccountingService(
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	paymentRepo payment.Repository,
	refundRepo refund.Repository,
	taxAppliedRepo taxapplied.Repository,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
	contractRepo contractRepo.Repository,
	pobService pobsvc.PerformanceObligationService,
) BillingAccountingService {
	return &billingAccountingService{
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		paymentRepo:    paymentRepo,
		refundRepo:     refundRepo,
		taxAppliedRepo: taxAppliedRepo,
		subRepo:        subRepo,
		customerRepo:   customerRepo,
		contractRepo:   contractRepo,
		pobService:     pobService,
	}
}

func (s *billingAccountingService) Load(ctx context.Context, events []domainAccounting.Event) (map[string]domainAccounting.Document, map[string]error, error) {
	var invoiceIDs []string
	var creditNoteIDs []string
	var paymentIDs []string
	var refundIDs []string
	for _, event := range events {
		switch event.Type {
		case types.JournalEventInvoiceFinalized, types.JournalEventInvoiceVoided:
			invoiceIDs = append(invoiceIDs, event.SourceID)
		case types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided:
			creditNoteIDs = append(creditNoteIDs, event.SourceID)
		case types.JournalEventPaymentSucceeded, types.JournalEventPaymentReversed:
			paymentIDs = append(paymentIDs, event.SourceID)
		case types.JournalEventRefundSucceeded:
			refundIDs = append(refundIDs, event.SourceID)
		default:
			return nil, nil, ierr.NewError("billing has no document for this event").
				WithReportableDetails(map[string]any{"event": event.Type}).
				Mark(ierr.ErrValidation)
		}
	}

	documents := map[string]domainAccounting.Document{}
	failed := map[string]error{}
	if len(invoiceIDs) > 0 {
		invoices, err := s.loadInvoices(ctx, lo.Uniq(invoiceIDs), failed)
		if err != nil {
			return nil, nil, err
		}
		for _, inv := range invoices {
			documents[inv.ID] = inv
		}
	}
	if len(creditNoteIDs) > 0 {
		filter := types.NewNoLimitCreditNoteFilter()
		filter.CreditNoteIDs = lo.Uniq(creditNoteIDs)
		creditNotes, err := s.loadCreditNotes(ctx, filter, failed)
		if err != nil {
			return nil, nil, err
		}
		for _, cn := range creditNotes {
			documents[cn.ID] = cn
		}
	}
	if len(paymentIDs) > 0 {
		payments, err := s.loadPayments(ctx, lo.Uniq(paymentIDs))
		if err != nil {
			return nil, nil, err
		}
		for _, p := range payments {
			documents[p.ID] = p
		}
	}
	if len(refundIDs) > 0 {
		refunds, err := s.loadRefunds(ctx, lo.Uniq(refundIDs))
		if err != nil {
			return nil, nil, err
		}
		for _, r := range refunds {
			documents[r.ID] = r
		}
	}
	return documents, failed, nil
}

// invoicesInBooks reads the invoices with their timezone and contract; an archived subscription's invoices get neither.
func (s *billingAccountingService) invoicesInBooks(ctx context.Context, invoiceIDs []string) ([]*invoice.Invoice, map[string]*time.Location, map[string]string, error) {
	// An empty ID list would read every invoice.
	if len(invoiceIDs) == 0 {
		return nil, nil, nil, nil
	}
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = invoiceIDs
	invoices, err := s.invoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, nil, nil, err
	}

	var subscriptionIDs []string
	var customerIDs []string
	for _, inv := range invoices {
		if inv.SubscriptionID != nil {
			subscriptionIDs = append(subscriptionIDs, *inv.SubscriptionID)
		} else {
			customerIDs = append(customerIDs, inv.CustomerID)
		}
	}

	timezoneByOwner := map[string]*time.Location{}
	contractIDBySubscription := map[string]string{}
	if len(subscriptionIDs) > 0 {
		subFilter := types.NewNoLimitSubscriptionFilter()
		subFilter.SubscriptionIDs = lo.Uniq(subscriptionIDs)
		// List keeps only active subscriptions by default; a cancelled one's invoices are in the books too.
		subFilter.SubscriptionStatus = types.AllSubscriptionStatuses()
		subs, err := s.subRepo.List(ctx, subFilter)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, sub := range subs {
			c, err := s.contractRepo.GetBySubscriptionID(ctx, sub.ID)
			if err != nil && !ierr.IsNotFound(err) {
				return nil, nil, nil, err
			}
			timezoneByOwner[sub.ID] = types.LoadTimezone(sub.Timezone)
			contractIDBySubscription[sub.ID] = c.ID()
		}
	}
	if len(customerIDs) > 0 {
		customerFilter := types.NewNoLimitCustomerFilter()
		customerFilter.CustomerIDs = lo.Uniq(customerIDs)
		// An empty filter list also returns archived customers: their invoices stay in the books.
		customerFilter.Filters = []*types.FilterCondition{}
		customers, err := s.customerRepo.List(ctx, customerFilter)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, c := range customers {
			timezoneByOwner[c.ID] = types.LoadTimezone(c.Timezone)
		}
	}

	timezoneByInvoice := map[string]*time.Location{}
	contractIDByInvoice := map[string]string{}
	for _, inv := range invoices {
		owner := lo.CoalesceOrEmpty(lo.FromPtr(inv.SubscriptionID), inv.CustomerID)
		timezone, found := timezoneByOwner[owner]
		if !found {
			continue
		}
		timezoneByInvoice[inv.ID] = timezone
		contractIDByInvoice[inv.ID] = contractIDBySubscription[owner]
	}
	return invoices, timezoneByInvoice, contractIDByInvoice, nil
}

// pobsByLine is each contract line's performance obligation, and an error for each subscription line that has none.
func (s *billingAccountingService) pobsByLine(ctx context.Context, linesByContract map[string][]*invoice.InvoiceLineItem) (map[string]*domainPOB.PerformanceObligation, map[string]error, error) {
	pobByLine := map[string]*domainPOB.PerformanceObligation{}
	missingByLine := map[string]error{}
	for contractID, lines := range linesByContract {
		pobs, err := s.pobService.POBsForInvoiceLines(ctx, contractID, lines)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(pobByLine, pobs)

		for _, li := range lines {
			if lo.FromPtr(li.SubscriptionLineItemID) == "" || pobs[li.ID] != nil {
				continue
			}
			missingByLine[li.ID] = ierr.NewError("performance obligation not found").
				WithHint("The contract has no performance obligation for the line's product and recognition method").
				WithReportableDetails(map[string]any{"contract_id": contractID, "invoice_line_item_id": li.ID, "price_id": lo.FromPtr(li.PriceID)}).
				Mark(ierr.ErrNotFound)
		}
	}
	return pobByLine, missingByLine, nil
}

func (s *billingAccountingService) loadInvoices(ctx context.Context, invoiceIDs []string, failed map[string]error) ([]domainAccounting.Invoice, error) {
	invoices, timezoneByInvoice, contractIDByInvoice, err := s.invoicesInBooks(ctx, invoiceIDs)
	if err != nil {
		return nil, err
	}

	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeInvoice
	taxFilter.EntityIDs = invoiceIDs
	taxes, err := s.taxAppliedRepo.List(ctx, taxFilter)
	if err != nil {
		return nil, err
	}
	taxesByInvoice := lo.GroupBy(taxes, func(t *taxapplied.TaxApplied) string { return t.EntityID })

	linesByContract := map[string][]*invoice.InvoiceLineItem{}
	for _, inv := range invoices {
		if contractID := contractIDByInvoice[inv.ID]; contractID != "" {
			linesByContract[contractID] = append(linesByContract[contractID], inv.LineItems...)
		}
	}
	pobByLine, missingByLine, err := s.pobsByLine(ctx, linesByContract)
	if err != nil {
		return nil, err
	}

	loaded := make([]domainAccounting.Invoice, 0, len(invoices))
	for _, inv := range invoices {
		timezone, found := timezoneByInvoice[inv.ID]
		if !found {
			continue
		}
		for _, li := range inv.LineItems {
			if missing := missingByLine[li.ID]; missing != nil {
				failed[inv.ID] = missing
			}
		}
		if failed[inv.ID] != nil {
			continue
		}
		loaded = append(loaded, accountingInvoice(inv, timezone, contractIDByInvoice[inv.ID], inv.LineNets(taxesByInvoice[inv.ID]), pobByLine))
	}
	return loaded, nil
}

// earnedOverTime reports whether an invoice line is a subscription charge; outside a contract a credit line is not.
func earnedOverTime(inv *invoice.Invoice, li *invoice.InvoiceLineItem, contractID string) bool {
	if inv.Metadata["wallet_transaction_id"] != "" || lo.FromPtr(li.SubscriptionLineItemID) == "" {
		return false
	}
	return contractID != "" || !li.Amount.IsNegative()
}

// netByLine is each line after discounts and before tax.
func accountingInvoice(inv *invoice.Invoice, timezone *time.Location, contractID string, netByLine map[string]decimal.Decimal, pobByLine map[string]*domainPOB.PerformanceObligation) domainAccounting.Invoice {
	data := domainAccounting.Invoice{
		ID:                inv.ID,
		CustomerID:        inv.CustomerID,
		ContractID:        contractID,
		Currency:          inv.Currency,
		Timezone:          timezone,
		FinalizedOn:       utils.LocalDay(inv.BillingDate(), timezone),
		Total:             inv.Total,
		WalletCreditsUsed: inv.TotalPrepaidCreditsApplied,
		Tax:               inv.TotalTax,
	}
	if inv.VoidedAt != nil {
		data.VoidedOn = utils.LocalDay(*inv.VoidedAt, timezone)
	}

	for _, li := range inv.LineItems {
		net := netByLine[li.ID]
		line := domainAccounting.Line{InvoiceLineItemID: li.ID, ProductID: lo.FromPtr(li.ProductID), Amount: net}
		line.PeriodStart = lo.FromPtrOr(li.PeriodStart, lo.FromPtr(inv.FinalizedAt))
		line.PeriodEnd = lo.FromPtrOr(li.PeriodEnd, line.PeriodStart)

		switch {
		case inv.Metadata["wallet_transaction_id"] != "":
			data.WalletTopUpLines = append(data.WalletTopUpLines, domainAccounting.Line{Amount: net})

		case !earnedOverTime(inv, li, contractID):
			data.EarnedWhenBilledLines = append(data.EarnedWhenBilledLines, line)

		default:
			// Only a contract's line has a POB.
			line.POBID = pobByLine[li.ID].ID()
			data.EarnedOverTimeLines = append(data.EarnedOverTimeLines, line)
		}
	}
	return data
}

func (s *billingAccountingService) loadCreditNotes(ctx context.Context, filter *types.CreditNoteFilter, failed map[string]error) ([]domainAccounting.CreditNote, error) {
	creditNotes, err := s.creditNoteRepo.List(ctx, filter)
	if err != nil || len(creditNotes) == 0 {
		return nil, err
	}
	creditNoteIDs := lo.Map(creditNotes, func(cn *creditnote.CreditNote, _ int) string { return cn.ID })

	invoiceIDs := lo.Map(creditNotes, func(cn *creditnote.CreditNote, _ int) string { return cn.InvoiceID })
	invoices, timezoneByInvoice, contractIDByInvoice, err := s.invoicesInBooks(ctx, lo.Uniq(invoiceIDs))
	if err != nil {
		return nil, err
	}
	invoiceByID := map[string]*invoice.Invoice{}
	invoiceLineByID := map[string]*invoice.InvoiceLineItem{}
	for _, inv := range invoices {
		invoiceByID[inv.ID] = inv
		for _, li := range inv.LineItems {
			invoiceLineByID[li.ID] = li
		}
	}

	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeCreditNote
	taxFilter.EntityIDs = creditNoteIDs
	taxes, err := s.taxAppliedRepo.List(ctx, taxFilter)
	if err != nil {
		return nil, err
	}
	taxByCreditNote := map[string]decimal.Decimal{}
	for _, t := range taxes {
		taxByCreditNote[t.EntityID] = taxByCreditNote[t.EntityID].Add(t.TaxAmount)
	}

	linesByContract := map[string][]*invoice.InvoiceLineItem{}
	for _, cn := range creditNotes {
		contractID := contractIDByInvoice[cn.InvoiceID]
		if contractID == "" {
			continue
		}
		for _, li := range cn.LineItems {
			if invoiceLine, found := invoiceLineByID[li.InvoiceLineItemID]; found {
				linesByContract[contractID] = append(linesByContract[contractID], invoiceLine)
			}
		}
	}
	pobByLine, missingByLine, err := s.pobsByLine(ctx, linesByContract)
	if err != nil {
		return nil, err
	}

	loaded := make([]domainAccounting.CreditNote, 0, len(creditNotes))
	for _, cn := range creditNotes {
		timezone, found := timezoneByInvoice[cn.InvoiceID]
		if !found || cn.FinalizedAt == nil {
			continue
		}
		for _, li := range cn.LineItems {
			if missing := missingByLine[li.InvoiceLineItemID]; missing != nil {
				failed[cn.ID] = missing
			}
		}
		if failed[cn.ID] != nil {
			continue
		}
		loaded = append(loaded, accountingCreditNote(cn, invoiceByID[cn.InvoiceID], timezone, contractIDByInvoice[cn.InvoiceID], taxByCreditNote[cn.ID], invoiceLineByID, pobByLine))
	}
	return loaded, nil
}

func accountingCreditNote(cn *creditnote.CreditNote, inv *invoice.Invoice, timezone *time.Location, contractID string, tax decimal.Decimal, invoiceLineByID map[string]*invoice.InvoiceLineItem, pobByLine map[string]*domainPOB.PerformanceObligation) domainAccounting.CreditNote {
	data := domainAccounting.CreditNote{
		ID:          cn.ID,
		InvoiceID:   cn.InvoiceID,
		CustomerID:  cn.CustomerID,
		ContractID:  contractID,
		Currency:    cn.Currency,
		Reason:      cn.Reason,
		FinalizedOn: utils.LocalDay(*cn.FinalizedAt, timezone),
		Total:       cn.TotalAmount,
		Tax:         tax,
	}
	if cn.VoidedAt != nil {
		data.VoidedOn = utils.LocalDay(*cn.VoidedAt, timezone)
	}

	// The lines add up to the total with tax, so the amount before tax is shared out over them.
	amountByLine := map[string]decimal.Decimal{}
	for _, li := range cn.LineItems {
		amountByLine[li.ID] = li.Amount
	}
	netByLine := utils.AllocateProRata(amountByLine, data.Total.Sub(data.Tax), types.GetCurrencyPrecision(cn.Currency))

	for _, li := range cn.LineItems {
		pob := pobByLine[li.InvoiceLineItemID]
		line := domainAccounting.Line{POBID: pob.ID(), Amount: netByLine[li.ID]}
		// A POB already says which line it is; outside one the invoice line does.
		if pob == nil {
			line.InvoiceLineItemID = li.InvoiceLineItemID
		}

		invoiceLine, found := invoiceLineByID[li.InvoiceLineItemID]
		if !found {
			data.EarnedWhenBilledLines = append(data.EarnedWhenBilledLines, line)
			continue
		}
		line.ProductID = lo.FromPtr(invoiceLine.ProductID)
		// An as-invoiced charge is fully earned once billed, so there is no deferred left to credit.
		if earnedOverTime(inv, invoiceLine, contractID) && pob.RecognitionMethod() != types.RecognitionMethodAsInvoiced {
			data.EarnedOverTimeLines = append(data.EarnedOverTimeLines, line)
		} else {
			data.EarnedWhenBilledLines = append(data.EarnedWhenBilledLines, line)
		}
	}
	return data
}

func (s *billingAccountingService) loadPayments(ctx context.Context, paymentIDs []string) ([]domainAccounting.Payment, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.PaymentIDs = paymentIDs
	payments, err := s.paymentRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	payments = lo.Filter(payments, func(p *payment.Payment, _ int) bool {
		return p.DestinationType == types.PaymentDestinationTypeInvoice && p.SucceededAt != nil
	})

	invoiceIDs := lo.Map(payments, func(p *payment.Payment, _ int) string { return p.DestinationID })
	invoices, timezoneByInvoice, contractIDByInvoice, err := s.invoicesInBooks(ctx, lo.Uniq(invoiceIDs))
	if err != nil {
		return nil, err
	}
	invoiceByID := lo.KeyBy(invoices, func(inv *invoice.Invoice) string { return inv.ID })

	loaded := make([]domainAccounting.Payment, 0, len(payments))
	for _, p := range payments {
		timezone, found := timezoneByInvoice[p.DestinationID]
		if !found {
			continue
		}
		data := domainAccounting.Payment{
			ID:             p.ID,
			CustomerID:     invoiceByID[p.DestinationID].CustomerID,
			ContractID:     contractIDByInvoice[p.DestinationID],
			Currency:       p.Currency,
			SucceededOn:    utils.LocalDay(*p.SucceededAt, timezone),
			Amount:         p.Amount,
			PaidFromWallet: p.PaymentMethodType == types.PaymentMethodTypeCredits,
		}
		reversedAt := lo.CoalesceOrEmpty(p.RefundedAt, p.VoidedAt)
		if (p.PaymentStatus == types.PaymentStatusRefunded || p.PaymentStatus == types.PaymentStatusVoided) && reversedAt != nil {
			data.ReversedOn = utils.LocalDay(*reversedAt, timezone)
		}
		loaded = append(loaded, data)
	}
	return loaded, nil
}

func (s *billingAccountingService) loadRefunds(ctx context.Context, refundIDs []string) ([]domainAccounting.Refund, error) {
	// Refunds have no list by ID.
	var refunds []*refund.Refund
	for _, id := range refundIDs {
		r, err := s.refundRepo.Get(ctx, id)
		if ierr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if r.Status == types.StatusPublished && r.IsSettled() && r.SucceededAt != nil {
			refunds = append(refunds, r)
		}
	}

	invoiceIDs := lo.Map(refunds, func(r *refund.Refund, _ int) string { return r.InvoiceID })
	invoices, timezoneByInvoice, contractIDByInvoice, err := s.invoicesInBooks(ctx, lo.Uniq(invoiceIDs))
	if err != nil {
		return nil, err
	}
	invoiceByID := lo.KeyBy(invoices, func(inv *invoice.Invoice) string { return inv.ID })

	loaded := make([]domainAccounting.Refund, 0, len(refunds))
	for _, r := range refunds {
		timezone, found := timezoneByInvoice[r.InvoiceID]
		if !found {
			continue
		}
		loaded = append(loaded, domainAccounting.Refund{
			ID:          r.ID,
			CustomerID:  invoiceByID[r.InvoiceID].CustomerID,
			ContractID:  contractIDByInvoice[r.InvoiceID],
			Currency:    r.Currency,
			SucceededOn: utils.LocalDay(*r.SucceededAt, timezone),
			Amount:      r.SettledAmount,
			ToWallet:    r.RefundDestination == types.RefundDestinationWallet,
		})
	}
	return loaded, nil
}

func (s *billingAccountingService) RevenueDocuments(ctx context.Context, scope domainJournal.Scope) ([]domainAccounting.Invoice, []domainAccounting.CreditNote, error) {
	filters := []*types.InvoiceFilter{types.NewNoLimitInvoiceFilter()}
	filters[0].InvoiceIDs = []string{scope.InvoiceID}
	if scope.ContractID != "" {
		associations, err := s.contractRepo.ListAssociations(ctx, scope.ContractID)
		if err != nil {
			return nil, nil, err
		}
		filters = nil
		for _, a := range associations {
			if a.EntityType() != types.RevRecEntityTypeSubscription {
				continue
			}
			f := types.NewNoLimitInvoiceFilter()
			f.SubscriptionID = a.EntityID()
			filters = append(filters, f)
		}
	}

	var invoiceIDs []string
	for _, f := range filters {
		f.SkipLineItems = true
		listed, err := s.invoiceRepo.List(ctx, f)
		if err != nil {
			return nil, nil, err
		}
		for _, inv := range listed {
			// A draft is not in the books.
			if inv.FinalizedAt != nil {
				invoiceIDs = append(invoiceIDs, inv.ID)
			}
		}
	}
	if len(invoiceIDs) == 0 {
		return nil, nil, nil
	}

	// Posting the document is what reports its failure.
	failed := map[string]error{}
	invoices, err := s.loadInvoices(ctx, invoiceIDs, failed)
	if err != nil {
		return nil, nil, err
	}
	creditNoteFilter := types.NewNoLimitCreditNoteFilter()
	creditNoteFilter.InvoiceIDs = invoiceIDs
	creditNotes, err := s.loadCreditNotes(ctx, creditNoteFilter, failed)
	if err != nil {
		return nil, nil, err
	}
	return invoices, creditNotes, nil
}

func (s *billingAccountingService) StandaloneInvoices(ctx context.Context, filters ...*types.InvoiceFilter) ([]*invoice.Invoice, error) {
	var invoices []*invoice.Invoice
	for _, f := range filters {
		f.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized, types.InvoiceStatusVoided}
		f.SkipLineItems = true
		listed, err := s.invoiceRepo.List(ctx, f)
		if err != nil {
			return nil, err
		}
		invoices = append(invoices, listed...)
	}
	invoices = lo.UniqBy(invoices, func(inv *invoice.Invoice) string { return inv.ID })
	// A wallet top-up is not a subscription charge.
	invoices = lo.Filter(invoices, func(inv *invoice.Invoice, _ int) bool {
		return lo.FromPtr(inv.SubscriptionID) != "" && inv.Metadata["wallet_transaction_id"] == ""
	})

	subscriptionIDs := lo.Uniq(lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return *inv.SubscriptionID }))
	standalone, err := s.standaloneSubscriptions(ctx, subscriptionIDs)
	if err != nil {
		return nil, err
	}
	return lo.Filter(invoices, func(inv *invoice.Invoice, _ int) bool { return standalone[*inv.SubscriptionID] }), nil
}

// standaloneSubscriptions is which of the subscriptions have no contract. An archived subscription is not, since its
// invoices never post billing either.
func (s *billingAccountingService) standaloneSubscriptions(ctx context.Context, subIDs []string) (map[string]bool, error) {
	covered := map[string]bool{}
	for _, ids := range lo.Chunk(subIDs, subscriptionIDsPerQuery) {
		contracts, err := s.contractRepo.List(ctx, &contractRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SubscriptionIDs: ids})
		if err != nil {
			return nil, err
		}
		for _, c := range contracts {
			sources, err := s.contractRepo.ListAssociations(ctx, c.ID())
			if err != nil {
				return nil, err
			}
			for _, source := range sources {
				if source.EntityType() == types.RevRecEntityTypeSubscription {
					covered[source.EntityID()] = true
				}
			}
		}
	}

	uncovered := lo.Reject(subIDs, func(id string, _ int) bool { return covered[id] })
	standalone := map[string]bool{}
	for _, ids := range lo.Chunk(uncovered, subscriptionIDsPerQuery) {
		filter := types.NewNoLimitSubscriptionFilter()
		filter.SubscriptionIDs = ids
		// List keeps only active subscriptions by default; a cancelled one's invoices still earn.
		filter.SubscriptionStatus = types.AllSubscriptionStatuses()
		subs, err := s.subRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, sub := range subs {
			standalone[sub.ID] = true
		}
	}
	return standalone, nil
}

func InvoiceEvents(inv *invoice.Invoice) []domainAccounting.Event {
	if inv.FinalizedAt == nil {
		return nil
	}
	events := []domainAccounting.Event{{Type: types.JournalEventInvoiceFinalized, SourceID: inv.ID}}
	if inv.InvoiceStatus == types.InvoiceStatusVoided && inv.VoidedAt != nil {
		events = append(events, domainAccounting.Event{Type: types.JournalEventInvoiceVoided, SourceID: inv.ID})
	}
	return events
}

func CreditNoteEvents(cn *creditnote.CreditNote) []domainAccounting.Event {
	if cn.FinalizedAt == nil {
		return nil
	}
	events := []domainAccounting.Event{{Type: types.JournalEventCreditNoteFinalized, SourceID: cn.ID}}
	if cn.CreditNoteStatus == types.CreditNoteStatusVoided && cn.VoidedAt != nil {
		events = append(events, domainAccounting.Event{Type: types.JournalEventCreditNoteVoided, SourceID: cn.ID})
	}
	return events
}

func PaymentEvents(p *payment.Payment) []domainAccounting.Event {
	return []domainAccounting.Event{
		{Type: types.JournalEventPaymentSucceeded, SourceID: p.ID},
		{Type: types.JournalEventPaymentReversed, SourceID: p.ID},
	}
}

func RefundEvents(r *refund.Refund) []domainAccounting.Event {
	return []domainAccounting.Event{{Type: types.JournalEventRefundSucceeded, SourceID: r.ID}}
}

func (s *billingAccountingService) EventsSince(ctx context.Context, since time.Time, scope domainJournal.Scope) ([]domainAccounting.Event, error) {
	invoiceFilters := []*types.InvoiceFilter{types.NewNoLimitInvoiceFilter()}
	switch {
	case scope.ContractID != "":
		associations, err := s.contractRepo.ListAssociations(ctx, scope.ContractID)
		if err != nil {
			return nil, err
		}
		invoiceFilters = nil
		for _, a := range associations {
			if a.EntityType() != types.RevRecEntityTypeSubscription {
				continue
			}
			f := types.NewNoLimitInvoiceFilter()
			f.SubscriptionID = a.EntityID()
			invoiceFilters = append(invoiceFilters, f)
		}

	case scope.CustomerID != "":
		invoiceFilters[0].CustomerID = scope.CustomerID
	}

	var all []domainAccounting.Event
	for _, f := range invoiceFilters {
		ofInvoices, err := eventsOfChanged(func(page *types.QueryFilter) ([]*invoice.Invoice, error) {
			f.QueryFilter, f.UpdatedAtGTE = page, &since
			return s.invoiceRepo.List(ctx, f)
		}, InvoiceEvents)
		if err != nil {
			return nil, err
		}
		all = append(all, ofInvoices...)
	}

	// An environment reads every credit note, payment and refund; a contract or customer reads those of its invoices.
	invoiceIDPages := [][]string{nil}
	if scope.ContractID != "" || scope.CustomerID != "" {
		invoiceIDs := lo.Map(all, func(e domainAccounting.Event, _ int) string { return e.SourceID })
		invoiceIDPages = lo.Chunk(lo.Uniq(invoiceIDs), invoiceIDsPerQuery)
	}
	for _, invoiceIDs := range invoiceIDPages {
		ofCreditNotes, err := eventsOfChanged(func(page *types.QueryFilter) ([]*creditnote.CreditNote, error) {
			f := types.NewNoLimitCreditNoteFilter()
			page.Sort, page.Order = lo.ToPtr("finalized_at"), lo.ToPtr("asc")
			f.QueryFilter, f.UpdatedAtGTE, f.InvoiceIDs = page, &since, invoiceIDs
			return s.creditNoteRepo.List(ctx, f)
		}, CreditNoteEvents)
		if err != nil {
			return nil, err
		}
		ofPayments, err := eventsOfChanged(func(page *types.QueryFilter) ([]*payment.Payment, error) {
			f := types.NewNoLimitPaymentFilter()
			f.QueryFilter, f.UpdatedAtGTE, f.DestinationIDs = page, &since, invoiceIDs
			return s.paymentRepo.List(ctx, f)
		}, PaymentEvents)
		if err != nil {
			return nil, err
		}
		ofRefunds, err := eventsOfChanged(func(page *types.QueryFilter) ([]*refund.Refund, error) {
			f := types.NewNoLimitRefundFilter()
			f.QueryFilter, f.UpdatedAtGTE, f.InvoiceIDs = page, &since, invoiceIDs
			return s.refundRepo.List(ctx, f)
		}, RefundEvents)
		if err != nil {
			return nil, err
		}
		all = slices.Concat(all, ofCreditNotes, ofPayments, ofRefunds)
	}
	return all, nil
}

const invoiceIDsPerQuery = 500

// eventsOfChanged keeps only each page's events, so an environment's documents are never all in memory.
// An archived or deleted document is listed too: Load leaves it out, so its entries are removed.
func eventsOfChanged[T any](list func(page *types.QueryFilter) ([]T, error), eventsOf func(T) []domainAccounting.Event) ([]domainAccounting.Event, error) {
	const pageSize = 500
	var all []domainAccounting.Event
	for _, status := range []types.Status{types.StatusPublished, types.StatusArchived, types.StatusDeleted} {
		for offset := 0; ; offset += pageSize {
			page := types.NewDefaultQueryFilter()
			page.Limit, page.Offset, page.Status = lo.ToPtr(pageSize), lo.ToPtr(offset), lo.ToPtr(status)
			documents, err := list(page)
			if err != nil {
				return nil, err
			}
			for _, document := range documents {
				all = append(all, eventsOf(document)...)
			}
			if len(documents) < pageSize {
				break
			}
		}
	}
	return all, nil
}
