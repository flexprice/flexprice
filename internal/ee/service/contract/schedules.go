package contract

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/shopspring/decimal"
)

const monthLayout = "2006-01"

func (c *contractIngestService) GetReviewSchedules(ctx context.Context, contractID string) (*dto.ContractSchedulesResponse, error) {
	ctx = types.WithForceWriter(ctx)
	contract, out, doc, err := c.loadReview(ctx, contractID)
	if err != nil {
		return nil, err
	}
	req, validations, err := c.buildDraft(ctx, contract, out, doc)
	if err != nil {
		return nil, err
	}

	resp := &dto.ContractSchedulesResponse{Invoices: []*dto.ContractScheduleInvoice{}, Months: []*dto.ContractScheduleMonth{}}
	if req.Currency == "" || req.TermStart == nil || len(req.Charges) == 0 {
		return resp, nil
	}

	// buildDraft adds one charge and one POB per billable charge, in this order.
	reviewed, err := c.reviewed(out.Result, doc)
	if err != nil {
		return nil, err
	}
	var sources []string
	for i, ch := range reviewed.Charges {
		if !c.isBillable(ch) {
			continue
		}
		// A recurring price has no total until what it covers is chosen.
		if !c.billsOnce(ch) && types.MonthsPerPeriod(types.BillingPeriod(ch.AmountPeriod.Value)) == 0 {
			return resp, nil
		}
		sources = append(sources, c.catalog.chargePath(i))
	}

	invoices := map[string]*dto.ContractScheduleInvoice{}
	var items []dto.CreateSubscriptionLineItemRequest
	for i, charge := range req.Charges {
		chargeItems, err := chargeLineItems(req, i, charge, charge.ProductID)
		if ierr.IsValidation(err) {
			return resp, nil
		}
		if err != nil {
			return nil, err
		}
		for _, item := range chargeItems {
			if err := addInvoiceLines(invoices, req, item, sources[i]); err != nil {
				return nil, err
			}
		}
		items = append(items, chargeItems...)
	}
	for _, inv := range invoices {
		// Billing skips an invoice that comes to 0.
		if !inv.Total.IsZero() {
			resp.Invoices = append(resp.Invoices, inv)
		}
	}
	sort.Slice(resp.Invoices, func(i, j int) bool { return resp.Invoices[i].Date < resp.Invoices[j].Date })

	pobs, err := c.draftPOBs(ctx, contract, req, sources, validations)
	if err != nil {
		return nil, err
	}
	addScheduleMonths(resp, req, items, pobs)
	return resp, nil
}

// draftPOBs are the unsaved POBs by charge path, without the ones whose revenue is invalid.
func (c *contractIngestService) draftPOBs(ctx context.Context, contract *domainContract.Contract, req *dto.CompleteDraftRequest, sources []string, validations []dto.ContractValidation) (map[string]*domainPOB.PerformanceObligation, error) {
	built, err := c.pobs.BuildForContract(ctx, contract, req.PerformanceObligations)
	if err != nil {
		return nil, err
	}
	stored, err := c.pobs.GetPerformanceObligations(ctx, &pobRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), ContractIDs: []string{contract.ID()}})
	if err != nil {
		return nil, err
	}

	pobs := map[string]*domainPOB.PerformanceObligation{}
	for i, source := range sources {
		pobs[source] = built[i]
		// A created contract keeps the amortization it was created with, whatever the tenant's setting is now.
		if len(stored.Items) > 0 {
			pobs[source] = domainPOB.NewBuilder(built[i]).WithAmortizationMethod(stored.Items[0].AmortizationMethod).Build()
		}
	}
	for _, v := range validations {
		if v.Stage == types.ContractReviewStepRevenue && v.Type == types.ContractValidationInvalid {
			delete(pobs, v.Path)
		}
	}
	return pobs, nil
}

// addInvoiceLines adds the item's lines to the invoices, by date: in advance at the start of each of its periods, in
// arrears at the end. A review's periods are always whole, so every line is the full price.
func addInvoiceLines(invoices map[string]*dto.ContractScheduleInvoice, req *dto.CompleteDraftRequest, item dto.CreateSubscriptionLineItemRequest, source string) error {
	price := item.Price
	periods := []types.Period{{Start: *item.StartDate, End: item.StartDate.AddDate(0, 0, 1)}}
	if price.BillingPeriod != types.BILLING_PERIOD_ONETIME {
		var err error
		periods, err = types.CalculateBillingPeriods(&types.CalculateBillingPeriodsParams{
			InitialPeriodStart: *item.StartDate,
			EndDate:            item.EndDate,
			Anchor:             *req.TermStart,
			PeriodCount:        price.BillingPeriodCount,
			BillingPeriod:      price.BillingPeriod,
			Timezone:           req.Timezone,
		})
		if err != nil {
			return err
		}
	}

	loc := types.LoadTimezone(req.Timezone)
	amount := types.RoundToCurrencyPrecision(*price.Amount, req.Currency)
	for _, period := range periods {
		billedOn := period.Start
		if price.InvoiceCadence == types.InvoiceCadenceArrear {
			billedOn = period.End
		}
		date := utils.LocalDay(billedOn, loc).Format(dateLayout)
		if invoices[date] == nil {
			invoices[date] = &dto.ContractScheduleInvoice{Date: date}
		}
		inv := invoices[date]
		inv.Total = inv.Total.Add(amount)
		inv.Lines = append(inv.Lines, dto.ContractScheduleLine{
			Source:      source,
			PeriodStart: utils.LocalDay(period.Start, loc).Format(dateLayout),
			PeriodEnd:   utils.LocalDay(period.End, loc).AddDate(0, 0, -1).Format(dateLayout),
			Amount:      amount,
		})
	}
	return nil
}

// addScheduleMonths fills the months and totals, from the term's first month to its last or the last invoice's.
func addScheduleMonths(resp *dto.ContractSchedulesResponse, req *dto.CompleteDraftRequest, items []dto.CreateSubscriptionLineItemRequest, pobs map[string]*domainPOB.PerformanceObligation) {
	loc := types.LoadTimezone(req.Timezone)
	lastDay := utils.LocalDay(req.TermEnd, loc).AddDate(0, 0, -1)
	if n := len(resp.Invoices); n > 0 && resp.Invoices[n-1].Date[:len(monthLayout)] > lastDay.Format(monthLayout) {
		lastDay = lastDay.AddDate(0, 0, 1)
	}

	byPeriod := map[string]*dto.ContractScheduleMonth{}
	for _, month := range utils.Months(utils.LocalDay(*req.TermStart, loc), lastDay) {
		m := &dto.ContractScheduleMonth{
			Period:             month.Format(monthLayout),
			InvoicedBySource:   map[string]decimal.Decimal{},
			RecognizedBySource: map[string]decimal.Decimal{},
		}
		start := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, loc)
		m.ARR = monthARR(items, start, req.Currency)
		addMonthRevenue(m, pobs, start, req.Currency)
		resp.RecognizedTotal = resp.RecognizedTotal.Add(m.Recognized)
		resp.Months = append(resp.Months, m)
		byPeriod[m.Period] = m
	}

	for _, inv := range resp.Invoices {
		m := byPeriod[inv.Date[:len(monthLayout)]]
		m.Invoiced = m.Invoiced.Add(inv.Total)
		resp.InvoicedTotal = resp.InvoicedTotal.Add(inv.Total)
		for _, line := range inv.Lines {
			m.InvoicedBySource[line.Source] = m.InvoicedBySource[line.Source].Add(line.Amount)
			if p := pobs[line.Source]; p != nil && p.RecognitionMethod() == types.RecognitionMethodAsInvoiced {
				m.RecognizedBySource[line.Source] = m.RecognizedBySource[line.Source].Add(line.Amount)
				m.Recognized = m.Recognized.Add(line.Amount)
				resp.RecognizedTotal = resp.RecognizedTotal.Add(line.Amount)
			}
		}
	}
}

func monthARR(items []dto.CreateSubscriptionLineItemRequest, start time.Time, currency string) decimal.Decimal {
	arr := decimal.Zero
	for _, item := range items {
		price := item.Price
		if price.BillingPeriod == types.BILLING_PERIOD_ONETIME || !item.StartDate.Before(start.AddDate(0, 1, 0)) || !item.EndDate.After(start) {
			continue
		}
		arr = arr.Add(types.Annualize(*price.Amount, price.BillingPeriod, price.BillingPeriodCount))
	}
	return types.RoundToCurrencyPrecision(arr, currency)
}

// addMonthRevenue is what is earned over time; an as-invoiced POB earns with its invoices instead. It rounds both
// cumulative amounts before subtracting, as recognition does.
func addMonthRevenue(m *dto.ContractScheduleMonth, pobs map[string]*domainPOB.PerformanceObligation, start time.Time, currency string) {
	for source, p := range pobs {
		if p.RecognitionMethod() == types.RecognitionMethodAsInvoiced {
			continue
		}
		earnedBy := func(asOf time.Time) decimal.Decimal {
			earned := domainRevrec.Earned(p.AllocatedAmount(), p.ServiceStart(), *p.ServiceEnd(), p.RecognitionMethod(), p.AmortizationMethod(), asOf, start.Location())
			return types.RoundToCurrencyPrecision(earned, currency)
		}
		amount := earnedBy(start.AddDate(0, 1, 0)).Sub(earnedBy(start))
		if !amount.IsZero() {
			m.RecognizedBySource[source] = amount
			m.Recognized = m.Recognized.Add(amount)
		}
	}
}
