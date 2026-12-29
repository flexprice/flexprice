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
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
)

type PerformanceObligationService interface {
	// BuildForContract returns the POBs CreateForContract would create, without saving them.
	BuildForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	CreateForContract(ctx context.Context, c *domainContract.Contract, reqs []dto.CreatePOBRequest) ([]*domainPOB.PerformanceObligation, error)
	SyncForContract(ctx context.Context, c *domainContract.Contract) ([]*domainPOB.PerformanceObligation, error)
	// POBsForInvoiceLines is the contract's POB for each invoice line's price; a line whose price has none is left out.
	POBsForInvoiceLines(ctx context.Context, contractID string, lines []*invoice.InvoiceLineItem) (map[string]*domainPOB.PerformanceObligation, error)
	List(ctx context.Context, filter *pobRepo.Filter) ([]*domainPOB.PerformanceObligation, error)
	GetPerformanceObligations(ctx context.Context, filter *pobRepo.Filter) (*dto.ListPerformanceObligationsResponse, error)
}

type performanceObligationService struct {
	pobRepo      pobRepo.Repository
	contractRepo contractRepo.Repository
	priceRepo    price.Repository
	settingsRepo settings.Repository
	journals     journalsvc.JournalService
}

func NewPerformanceObligationService(
	pobRepo pobRepo.Repository,
	contractRepo contractRepo.Repository,
	priceRepo price.Repository,
	settingsRepo settings.Repository,
	journals journalsvc.JournalService,
) PerformanceObligationService {
	return &performanceObligationService{
		pobRepo:      pobRepo,
		contractRepo: contractRepo,
		priceRepo:    priceRepo,
		settingsRepo: settingsRepo,
		journals:     journals,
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

func (s *performanceObligationService) POBsForInvoiceLines(ctx context.Context, contractID string, lines []*invoice.InvoiceLineItem) (map[string]*domainPOB.PerformanceObligation, error) {
	lines = lo.Filter(lines, func(li *invoice.InvoiceLineItem, _ int) bool {
		return lo.FromPtr(li.SubscriptionLineItemID) != ""
	})
	if len(lines) == 0 {
		return map[string]*domainPOB.PerformanceObligation{}, nil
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

	pobByLine := make(map[string]*domainPOB.PerformanceObligation, len(lines))
	for _, li := range lines {
		if p, found := pricePOBs[lo.FromPtr(li.PriceID)]; found {
			pobByLine[li.ID] = p
		}
	}
	return pobByLine, nil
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
