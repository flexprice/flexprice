package pob

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// PerformanceObligationService creates a contract's performance obligations and keeps their status in step with the contract.
type PerformanceObligationService interface {
	// BuildForContract returns the POBs CreateForContract would create, without saving them.
	BuildForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	CreateForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	SyncForContract(ctx context.Context, c *domainContract.Contract) ([]*domainPOB.PerformanceObligation, error)
	// EarnedToDate is, for each asOf, what each of the contract's POBs earned before asOf's local day, keyed by POB ID,
	// with every POB of the contract present. Credit notes count up to asOf's day, and an asOf on today, a local day,
	// also counts today's unless today is a month's first. It is the one place recognition and reports read earned
	// revenue from.
	EarnedToDate(ctx context.Context, req dto.EarnedToDateRequest) ([]map[string]decimal.Decimal, error)
	Reconcile(ctx context.Context, contractID string) error
	// POBIDForInvoiceLine is the contract's POB for the line's price, empty without a subscription line item; NotFound
	// when the contract has none for it.
	POBIDForInvoiceLine(ctx context.Context, contractID string, li *invoice.InvoiceLineItem) (string, error)
	GetPerformanceObligation(ctx context.Context, id string) (*dto.PerformanceObligationResponse, error)
	GetPerformanceObligations(ctx context.Context, filter *pobRepo.Filter) (*dto.ListPerformanceObligationsResponse, error)
}

type performanceObligationService struct {
	pobRepo        pobRepo.Repository
	contractRepo   contractRepo.Repository
	subRepo        subscription.Repository
	invoiceRepo    invoice.Repository
	taxAppliedRepo taxapplied.Repository
	priceRepo      price.Repository
	settingsRepo   settings.Repository
	journalRepo    journalRepo.Repository
}

func NewPerformanceObligationService(
	pobRepo pobRepo.Repository,
	contractRepo contractRepo.Repository,
	subRepo subscription.Repository,
	invoiceRepo invoice.Repository,
	taxAppliedRepo taxapplied.Repository,
	priceRepo price.Repository,
	settingsRepo settings.Repository,
	journalRepo journalRepo.Repository,
) PerformanceObligationService {
	return &performanceObligationService{
		pobRepo:        pobRepo,
		contractRepo:   contractRepo,
		subRepo:        subRepo,
		invoiceRepo:    invoiceRepo,
		taxAppliedRepo: taxAppliedRepo,
		priceRepo:      priceRepo,
		settingsRepo:   settingsRepo,
		journalRepo:    journalRepo,
	}
}

// CreateForContract creates the requested POBs of the contract, each with its status derived from the contract.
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

// Reconcile re-runs SyncForContract against the contract as stored; it is idempotent. Callers sync the contract first
// when its status may be stale.
func (s *performanceObligationService) Reconcile(ctx context.Context, contractID string) error {
	c, err := s.contractRepo.GetByID(ctx, contractID)
	if err != nil {
		return err
	}
	_, err = s.SyncForContract(ctx, c)
	return err
}

// GetPerformanceObligation returns the POB.
func (s *performanceObligationService) GetPerformanceObligation(ctx context.Context, id string) (*dto.PerformanceObligationResponse, error) {
	p, err := s.pobRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	resp := dto.NewPerformanceObligationResponse(p)
	if err := s.addEarnedToDate(ctx, []*dto.PerformanceObligationResponse{resp}); err != nil {
		return nil, err
	}
	return resp, nil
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

// addEarnedToDate sets each POB's earned to date from the revenue lines its contract's posted journal entries carry.
func (s *performanceObligationService) addEarnedToDate(ctx context.Context, items []*dto.PerformanceObligationResponse) error {
	now := clock.Now()
	for contractID, contractItems := range lo.GroupBy(items, func(p *dto.PerformanceObligationResponse) string { return p.ContractID }) {
		c, err := s.contractRepo.GetByID(ctx, contractID)
		if err != nil {
			return err
		}
		sums, err := s.journalRepo.SumLines(ctx, &journalRepo.SumFilter{
			Currency:      c.Currency(),
			PeriodStart:   now,
			PeriodEnd:     now,
			Accounts:      []types.LedgerAccountKey{types.LedgerAccountRevenue},
			EntryStatuses: []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusFinalized},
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
// its service dates, an as-consumed POB what its subscriptions bill and accrue, one load per subscription for all asOfs.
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
	allocated, billed := lo.FilterReject(pobs, func(p *domainPOB.PerformanceObligation, _ int) bool { return earnsAllocation(p) })
	for _, p := range allocated {
		end := lo.FromPtrOr(p.ServiceEnd(), p.ServiceStart())
		for i, asOf := range req.AsOfs {
			earned[i][p.ID()] = domainRevrec.Earned(p.AllocatedAmount(), p.ServiceStart(), end, p.RecognitionMethod(), p.AmortizationMethod(), asOf, loc)
		}
	}
	if len(billed) == 0 {
		return earned, nil
	}

	for _, sub := range subs {
		inputs, err := s.loadEarningInputs(ctx, sub)
		if err != nil {
			return nil, err
		}
		pricePOBs, err := s.pobsByPrice(ctx, billed, inputs.priceIDs())
		if err != nil {
			return nil, err
		}

		for i, asOf := range req.AsOfs {
			for pobID, amount := range earnedByPOB(pricePOBs, inputs, asOf, types.LoadTimezone(sub.Timezone)) {
				earned[i][pobID] = earned[i][pobID].Add(amount)
			}
		}
	}

	if s.journalRepo != nil {
		billedIDs := lo.Map(billed, func(p *domainPOB.PerformanceObligation, _ int) string { return p.ID() })
		cnEntries, err := s.journalRepo.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			POBIDs:      billedIDs,
			EventTypes:  []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided},
			Accounts:    []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
		})
		if err != nil {
			return nil, err
		}
		for i, asOf := range req.AsOfs {
			subtractCredits(earned[i], cnEntries, utils.LocalDay(asOf, loc), req.Today)
		}
	}

	return earned, nil
}

// subtractCredits takes the credit notes dated before asOfDay off each POB's earned, floored at zero, and asOfDay's own
// when it is today and not a month's first day.
func subtractCredits(earned map[string]decimal.Decimal, cnEntries []*domainJournal.Entry, asOfDay, today time.Time) {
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
	for pobID, net := range credited {
		if cur, ok := earned[pobID]; ok {
			earned[pobID] = decimal.Max(cur.Add(net), decimal.Zero)
		}
	}
}

// earnsAllocation reports whether the POB earns its allocation over its service dates rather than what is billed: every
// POB but an as-consumed one.
// e.g. a 60,000 straight-line POB over 2026 earns 5,000 a month however it is billed.
func earnsAllocation(p *domainPOB.PerformanceObligation) bool {
	return p.RecognitionMethod() != types.RecognitionMethodAsConsumed
}

// earningInputs is what a subscription's POBs earn from: its finalized invoices and their applied taxes.
type earningInputs struct {
	invoices []*invoice.Invoice
	taxes    []*taxapplied.TaxApplied
}

// priceIDs is every price the inputs' invoice lines bill.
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

// earnedByPOB is what each POB earned before asOf's local day, keyed by POB ID. pricePOBs maps each price to its POB.
// Each finalized invoice line earns its LineNets amount over its own service period with the POB's methods, usage daily
// (a line with no period earns at finalization); proration lines simply add.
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
			// Usage earns on the days its line covers.
			amortization := lo.Ternary(p.RecognitionMethod() == types.RecognitionMethodAsConsumed, types.AmortizationDaily, p.AmortizationMethod())
			earned[p.ID()] = earned[p.ID()].Add(domainRevrec.Earned(nets[line.ID], start, end, p.RecognitionMethod(), amortization, asOf, loc))
		}
	}

	return earned
}

func (s *performanceObligationService) POBIDForInvoiceLine(ctx context.Context, contractID string, li *invoice.InvoiceLineItem) (string, error) {
	if li == nil || lo.FromPtr(li.SubscriptionLineItemID) == "" {
		return "", nil
	}
	pobs, err := s.pobRepo.List(ctx, &pobRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), ContractIDs: []string{contractID}})
	if err != nil {
		return "", err
	}
	pricePOBs, err := s.pobsByPrice(ctx, pobs, []string{lo.FromPtr(li.PriceID)})
	if err != nil {
		return "", err
	}
	p, ok := pricePOBs[lo.FromPtr(li.PriceID)]
	if !ok {
		return "", ierr.NewError("performance obligation not found").
			WithHint("The contract has no performance obligation for the line's product and recognition method").
			WithReportableDetails(map[string]any{"contract_id": contractID, "invoice_line_item_id": li.ID, "price_id": lo.FromPtr(li.PriceID)}).
			Mark(ierr.ErrNotFound)
	}
	return p.ID(), nil
}

// pobsByPrice maps each price to the POB for its Product and the recognition method it earns by; a price with no such
// POB is left out.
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

// RecognitionMethods are the ways a price's charge can earn, preferred first. An invoice line's POB is the contract's
// POB with the price's product and the first of these it has.
// e.g. a monthly charge earns evenly, or on delivery when that is its product's only fixed POB.
func RecognitionMethods(priceType types.PriceType, billingPeriod types.BillingPeriod) []types.RecognitionMethod {
	switch {
	case priceType == types.PRICE_TYPE_USAGE:
		return []types.RecognitionMethod{types.RecognitionMethodAsConsumed}
	case billingPeriod == types.BILLING_PERIOD_ONETIME:
		return []types.RecognitionMethod{types.RecognitionMethodPointInTime, types.RecognitionMethodStraightLine}
	default:
		return []types.RecognitionMethod{types.RecognitionMethodStraightLine, types.RecognitionMethodPointInTime}
	}
}

// derivePOB returns the POB with its status derived from the contract and its service end.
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
