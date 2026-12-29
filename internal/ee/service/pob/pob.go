package pob

import (
	"context"
	"maps"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type PerformanceObligationService interface {
	// BuildForContract returns the POBs CreateForContract would create, without saving them.
	BuildForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	CreateForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	SyncForContract(ctx context.Context, c *domainContract.Contract) ([]*domainPOB.PerformanceObligation, error)
	// EarnedToDate is what each of the contract's POBs earned before each asOf's local day, keyed by POB ID, less credit notes.
	EarnedToDate(ctx context.Context, req dto.EarnedToDateRequest) ([]map[string]decimal.Decimal, error)
	// POBIDsForInvoiceLines is the contract's POB for each invoice line's price; a line whose price has none is left out.
	POBIDsForInvoiceLines(ctx context.Context, contractID string, lines []*invoice.InvoiceLineItem) (map[string]string, error)
	List(ctx context.Context, filter *pobRepo.Filter) ([]*domainPOB.PerformanceObligation, error)
	GetPerformanceObligations(ctx context.Context, filter *pobRepo.Filter) (*dto.ListPerformanceObligationsResponse, error)
}

type performanceObligationService struct {
	pobRepo        pobRepo.Repository
	contractRepo   contractRepo.Repository
	subRepo        subscription.Repository
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	taxAppliedRepo taxapplied.Repository
	priceRepo      price.Repository
	settingsRepo   settings.Repository
	journals       journalsvc.JournalService
}

func NewPerformanceObligationService(
	pobRepo pobRepo.Repository,
	contractRepo contractRepo.Repository,
	subRepo subscription.Repository,
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	priceRepo price.Repository,
	settingsRepo settings.Repository,
	journals journalsvc.JournalService,
) PerformanceObligationService {
	return &performanceObligationService{
		pobRepo:        pobRepo,
		contractRepo:   contractRepo,
		subRepo:        subRepo,
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		taxAppliedRepo: taxAppliedRepo,
		priceRepo:      priceRepo,
		settingsRepo:   settingsRepo,
		journals:       journals,
	}
}

func (s *performanceObligationService) CreateForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error) {
	pobs, err := s.BuildForContract(ctx, c, reqs)
	if err != nil {
		return nil, err
	}
	for _, p := range pobs {
		if err := s.pobRepo.Create(ctx, p); err != nil {
			return nil, err
		}
	}
	return pobs, nil
}

func (s *performanceObligationService) BuildForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error) {
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return nil, err
	}
	amortization := cfg.EffectiveAmortizationMethod()

	now := clock.Now()
	pobs := make([]*domainPOB.PerformanceObligation, 0, len(reqs))
	for _, req := range reqs {
		p := domainPOB.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PERFORMANCE_OBLIGATION)).
			WithContractID(c.ID()).
			WithProductID(req.ProductID).
			WithAllocatedAmount(req.AllocatedAmount).
			WithName(req.Name).
			WithRecognitionMethod(req.RecognitionMethod).
			WithAmortizationMethod(amortization).
			WithServiceStart(req.ServiceStart).
			WithServiceEnd(lo.ToPtr(req.ServiceEnd)).
			WithStatus(types.StatusPublished).
			WithCreatedAt(now).
			WithUpdatedAt(now).
			Build()
		pobs = append(pobs, derivePOB(p, c, now))
	}
	return pobs, nil
}

// SyncForContract derives the status of each of the contract's POBs from the contract and the POB's service end; it is
// idempotent.
func (s *performanceObligationService) SyncForContract(ctx context.Context, c *domainContract.Contract) ([]*domainPOB.PerformanceObligation, error) {
	pobs, err := s.pobRepo.List(ctx, &pobRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		ContractIDs: []string{c.ID()},
	})
	if err != nil {
		return nil, err
	}

	now := clock.Now()
	synced := make([]*domainPOB.PerformanceObligation, 0, len(pobs))
	for _, existing := range pobs {
		next := derivePOB(existing, c, now)
		if next.POBStatus() != existing.POBStatus() {
			if err := s.pobRepo.Update(ctx, next); err != nil {
				return nil, err
			}
		}
		synced = append(synced, next)
	}
	return synced, nil
}

func (s *performanceObligationService) List(ctx context.Context, filter *pobRepo.Filter) ([]*domainPOB.PerformanceObligation, error) {
	return s.pobRepo.List(ctx, filter)
}

func (s *performanceObligationService) GetPerformanceObligations(ctx context.Context, filter *pobRepo.Filter) (*dto.ListPerformanceObligationsResponse, error) {
	if filter == nil {
		filter = pobRepo.NewFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	pobs, err := s.pobRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count := len(pobs)
	if !filter.IsUnlimited() {
		count, err = s.pobRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	items := lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) *dto.PerformanceObligationResponse {
		return dto.NewPerformanceObligationResponse(p)
	})
	if err := s.addEarnedToDate(ctx, items); err != nil {
		return nil, err
	}
	return &dto.ListPerformanceObligationsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *performanceObligationService) addEarnedToDate(ctx context.Context, items []*dto.PerformanceObligationResponse) error {
	now := clock.Now()
	for contractID, contractItems := range lo.GroupBy(items, func(p *dto.PerformanceObligationResponse) string { return p.ContractID }) {
		c, err := s.contractRepo.GetByID(ctx, contractID)
		if err != nil {
			return err
		}
		sums, err := s.journals.SumLines(ctx, &journalRepo.SumFilter{
			Currency:      c.Currency(),
			PeriodStart:   now,
			PeriodEnd:     now,
			Accounts:      []types.LedgerAccountKey{types.LedgerAccountRevenue},
			EntryStatuses: []types.JournalEntryStatus{types.JournalEntryStatusDraft},
			ContractIDs:   []string{contractID},
			POBIDs:        lo.Map(contractItems, func(p *dto.PerformanceObligationResponse, _ int) string { return p.ID }),
			GroupBy:       []types.RevenueReportGroupBy{types.RevenueReportGroupByPOB},
		})
		if err != nil {
			return err
		}
		earned := map[string]decimal.Decimal{}
		for _, sum := range sums {
			id := lo.FromPtr(sum.POBID)
			earned[id] = earned[id].Add(sum.Net)
		}
		for _, p := range contractItems {
			p.EarnedToDate = earned[p.ID]
		}
	}
	return nil
}

// EarnedToDate earns every POB of the contract for each asOf: a straight-line or point-in-time POB its allocation over
// its service dates, an as-consumed or as-invoiced POB what its subscriptions bill, one load per subscription for all asOfs.
func (s *performanceObligationService) EarnedToDate(ctx context.Context, req dto.EarnedToDateRequest) ([]map[string]decimal.Decimal, error) {
	pobs, err := s.pobRepo.List(ctx, &pobRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		ContractIDs: []string{req.ContractID},
	})
	if err != nil {
		return nil, err
	}

	earned := make([]map[string]decimal.Decimal, len(req.AsOfs))
	for i := range earned {
		earned[i] = lo.SliceToMap(pobs, func(p *domainPOB.PerformanceObligation) (string, decimal.Decimal) { return p.ID(), decimal.Zero })
	}
	if len(pobs) == 0 || len(req.AsOfs) == 0 {
		return earned, nil
	}

	sources, err := s.contractRepo.ListAssociations(ctx, req.ContractID)
	if err != nil {
		return nil, err
	}
	var subs []*subscription.Subscription
	for _, source := range sources {
		if source.EntityType() != types.RevRecEntityTypeSubscription {
			continue
		}
		sub, err := s.subRepo.Get(ctx, source.EntityID())
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}

	// The contract's months are its subscription's local months.
	loc := time.UTC
	if len(subs) > 0 {
		loc = types.LoadTimezone(subs[0].Timezone)
	}
	allocated, billed := lo.FilterReject(pobs, func(p *domainPOB.PerformanceObligation, _ int) bool {
		return !p.RecognitionMethod().EarnsFromInvoices()
	})
	for _, p := range allocated {
		end := lo.FromPtrOr(p.ServiceEnd(), p.ServiceStart())
		for i, asOf := range req.AsOfs {
			earned[i][p.ID()] = domainRevrec.Earned(p.AllocatedAmount(), p.ServiceStart(), end, p.RecognitionMethod(), p.AmortizationMethod(), asOf, loc)
		}
	}
	if len(billed) == 0 {
		subs = nil
	}
	for _, sub := range subs {
		inputs, err := s.loadEarningInputs(ctx, sub)
		if err != nil {
			return nil, err
		}
		pricePOBs, err := s.pobsByPrice(ctx, pobs, inputs.priceIDs())
		if err != nil {
			return nil, err
		}
		// e.g. a product's monthly fee is straight-line and its usage as-invoiced: the fee's lines earn nothing here.
		maps.DeleteFunc(pricePOBs, func(_ string, p *domainPOB.PerformanceObligation) bool {
			return !p.RecognitionMethod().EarnsFromInvoices()
		})

		for i, asOf := range req.AsOfs {
			for pobID, amount := range earnedByPOB(pricePOBs, inputs, asOf, types.LoadTimezone(sub.Timezone)) {
				earned[i][pobID] = earned[i][pobID].Add(amount)
			}
		}
	}

	if s.journals == nil {
		return earned, nil
	}
	cnEntries, err := s.journals.List(ctx, &journalRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		POBIDs:      lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) string { return p.ID() }),
		EventTypes:  []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided},
		Accounts:    []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
	})
	if err != nil || len(cnEntries) == 0 {
		return earned, err
	}

	// A credit note for a billing error, a duplicate or fraud corrects the bill, so a fixed charge keeps its revenue.
	cnFilter := types.NewNoLimitCreditNoteFilter()
	cnFilter.CreditNoteIDs = lo.Uniq(lo.Map(cnEntries, func(e *domainJournal.Entry, _ int) string { return e.SourceEntityID() }))
	creditNotes, err := s.creditNoteRepo.List(ctx, cnFilter)
	if err != nil {
		return nil, err
	}
	correctsBill := map[string]bool{}
	for _, cn := range creditNotes {
		correctsBill[cn.ID] = cn.Reason.CorrectsBill()
	}
	lowersRevenue := lo.Reject(cnEntries, func(e *domainJournal.Entry, _ int) bool { return correctsBill[e.SourceEntityID()] })

	for i, asOf := range req.AsOfs {
		asOfDay := utils.LocalDay(asOf, loc)
		subtractCredits(earned[i], billed, cnEntries, asOfDay, req.Today)
		subtractCredits(earned[i], allocated, lowersRevenue, asOfDay, req.Today)
	}
	return earned, nil
}

// e.g. 120 a year with 50 credited has earned 11.67 by end of February, not 20; a POB earned from invoices loses the 50 itself.
func subtractCredits(earned map[string]decimal.Decimal, pobs []*domainPOB.PerformanceObligation, cnEntries []*domainJournal.Entry, asOfDay, today time.Time) {
	countsAsOfDay := asOfDay.Equal(today) && asOfDay.Day() != 1
	// Each POB's credits are netted first and floored once, so a void and its credit note cancel in any order.
	credited := map[string]decimal.Decimal{}
	for _, e := range cnEntries {
		if e.BusinessDate().After(asOfDay) || (e.BusinessDate().Equal(asOfDay) && !countsAsOfDay) {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() == types.LedgerAccountDeferredRevenue {
				credited[l.POBID()] = credited[l.POBID()].Add(l.Net())
			}
		}
	}
	for _, p := range pobs {
		net, isCredited := credited[p.ID()]
		switch {
		case !isCredited:
		case p.RecognitionMethod().EarnsFromInvoices():
			earned[p.ID()] = decimal.Max(earned[p.ID()].Add(net), decimal.Zero)
		case p.AllocatedAmount().IsPositive():
			left := decimal.Max(p.AllocatedAmount().Add(net), decimal.Zero)
			earned[p.ID()] = earned[p.ID()].Mul(left).Div(p.AllocatedAmount())
		}
	}
}

type earningInputs struct {
	invoices []*invoice.Invoice
	taxes    []*taxapplied.TaxApplied
}

func (in *earningInputs) priceIDs() []string {
	var ids []string
	for _, inv := range in.invoices {
		for _, line := range inv.LineItems {
			ids = append(ids, lo.FromPtr(line.PriceID))
		}
	}
	return ids
}

// loadEarningInputs reads the subscription's finalized invoices (voided and draft ones never earn) with all their lines
// and their taxes, so usage is recognized only once invoiced.
func (s *performanceObligationService) loadEarningInputs(ctx context.Context, sub *subscription.Subscription) (*earningInputs, error) {
	invoiceFilter := types.NewNoLimitInvoiceFilter()
	invoiceFilter.SubscriptionID = sub.ID
	invoiceFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	invoices, err := s.invoiceRepo.List(ctx, invoiceFilter)
	if err != nil {
		return nil, err
	}

	var taxes []*taxapplied.TaxApplied
	if len(invoices) > 0 {
		taxFilter := types.NewNoLimitTaxAppliedFilter()
		taxFilter.EntityType = types.TaxRateEntityTypeInvoice
		taxFilter.EntityIDs = lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.ID })
		if taxes, err = s.taxAppliedRepo.List(ctx, taxFilter); err != nil {
			return nil, err
		}
	}

	return &earningInputs{invoices: invoices, taxes: taxes}, nil
}

// earnedByPOB is what each POB earned before asOf's local day; each finalized invoice line earns over its own service
// period, or in full on the invoice's date when as-invoiced.
// e.g. a $90 April line and a −$30 and a +$40 proration line over [Apr 21, May 1): by May 1 → 100.
func earnedByPOB(pricePOBs map[string]*domainPOB.PerformanceObligation, inputs *earningInputs, asOf time.Time, loc *time.Location) map[string]decimal.Decimal {
	earned := make(map[string]decimal.Decimal)

	for _, inv := range inputs.invoices {
		nets := inv.LineNets(inputs.taxes)
		for _, line := range inv.LineItems {
			// A line with no subscription line item posts straight to revenue, so it earns nothing here.
			if lo.FromPtr(line.SubscriptionLineItemID) == "" {
				continue
			}
			p, ok := pricePOBs[lo.FromPtr(line.PriceID)]
			if !ok {
				continue
			}

			// e.g. a one-time line with no period earns in full when the invoice is finalized
			start := lo.FromPtrOr(line.PeriodStart, lo.FromPtr(inv.FinalizedAt))
			end := lo.FromPtrOr(line.PeriodEnd, start)
			// e.g. December usage invoiced on Jan 1 is January revenue
			if p.RecognitionMethod() == types.RecognitionMethodAsInvoiced {
				start, end = inv.BillingDate(), inv.BillingDate()
			}
			// Usage earns on the days its line covers.
			amortization := lo.Ternary(p.RecognitionMethod() == types.RecognitionMethodAsConsumed, types.AmortizationDaily, p.AmortizationMethod())
			earned[p.ID()] = earned[p.ID()].Add(domainRevrec.Earned(nets[line.ID], start, end, p.RecognitionMethod(), amortization, asOf, loc))
		}
	}

	return earned
}

func (s *performanceObligationService) POBIDsForInvoiceLines(ctx context.Context, contractID string, lines []*invoice.InvoiceLineItem) (map[string]string, error) {
	lines = lo.Filter(lines, func(li *invoice.InvoiceLineItem, _ int) bool {
		return lo.FromPtr(li.SubscriptionLineItemID) != ""
	})
	if len(lines) == 0 {
		return map[string]string{}, nil
	}

	pobs, err := s.pobRepo.List(ctx, &pobRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), ContractIDs: []string{contractID}})
	if err != nil {
		return nil, err
	}
	priceIDs := lo.Map(lines, func(li *invoice.InvoiceLineItem, _ int) string { return lo.FromPtr(li.PriceID) })
	pricePOBs, err := s.pobsByPrice(ctx, pobs, priceIDs)
	if err != nil {
		return nil, err
	}

	pobIDs := make(map[string]string, len(lines))
	for _, li := range lines {
		if p, found := pricePOBs[lo.FromPtr(li.PriceID)]; found {
			pobIDs[li.ID] = p.ID()
		}
	}
	return pobIDs, nil
}

// pobsByPrice maps each price to the POB of its product and recognition method.
// e.g. a usage price of prod_api → the (prod_api, as_consumed) POB.
func (s *performanceObligationService) pobsByPrice(ctx context.Context, pobs []*domainPOB.PerformanceObligation, priceIDs []string) (map[string]*domainPOB.PerformanceObligation, error) {
	priceIDs = lo.Compact(lo.Uniq(priceIDs))
	if len(pobs) == 0 || len(priceIDs) == 0 {
		return map[string]*domainPOB.PerformanceObligation{}, nil
	}
	prices, err := s.priceRepo.ListByIDs(ctx, priceIDs)
	if err != nil {
		return nil, err
	}

	type key struct {
		productID string
		method    types.RecognitionMethod
	}
	byKey := lo.SliceToMap(pobs, func(p *domainPOB.PerformanceObligation) (key, *domainPOB.PerformanceObligation) {
		return key{productID: p.ProductID(), method: p.RecognitionMethod()}, p
	})

	pricePOBs := make(map[string]*domainPOB.PerformanceObligation, len(prices))
	for _, pr := range prices {
		if pr.ProductID == "" {
			continue
		}
		for _, method := range RecognitionMethods(pr.Type, pr.BillingPeriod) {
			if p, ok := byKey[key{productID: pr.ProductID, method: method}]; ok {
				pricePOBs[pr.ID] = p
				break
			}
		}
	}
	return pricePOBs, nil
}

// RecognitionMethods are the ways a price's charge can earn, preferred first.
// e.g. a monthly charge earns evenly, or on delivery when that is its product's only fixed POB.
func RecognitionMethods(priceType types.PriceType, billingPeriod types.BillingPeriod) []types.RecognitionMethod {
	switch {
	case priceType == types.PRICE_TYPE_USAGE:
		return []types.RecognitionMethod{types.RecognitionMethodAsConsumed, types.RecognitionMethodAsInvoiced}
	case billingPeriod == types.BILLING_PERIOD_ONETIME:
		return []types.RecognitionMethod{types.RecognitionMethodPointInTime, types.RecognitionMethodStraightLine, types.RecognitionMethodAsInvoiced}
	default:
		return []types.RecognitionMethod{types.RecognitionMethodStraightLine, types.RecognitionMethodPointInTime, types.RecognitionMethodAsInvoiced}
	}
}

// e.g. a draft contract's POB is a draft; an active contract's POB whose service end has passed is satisfied.
func derivePOB(existing *domainPOB.PerformanceObligation, c *domainContract.Contract, now time.Time) *domainPOB.PerformanceObligation {
	status := types.PerformanceObligationStatusActive
	switch {
	case c.ContractStatus() == types.ContractStatusDraft:
		status = types.PerformanceObligationStatusDraft
	case c.ContractStatus() == types.ContractStatusCancelled:
		status = types.PerformanceObligationStatusCancelled
	case c.ContractStatus() == types.ContractStatusEnded:
		status = types.PerformanceObligationStatusSatisfied
	case existing.ServiceEnd() != nil && !existing.ServiceEnd().After(now):
		status = types.PerformanceObligationStatusSatisfied
	}

	return domainPOB.NewBuilder(existing).WithPOBStatus(status).Build()
}
