package contract

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	monthLayout = "2006-01"
	// sourceKey is the metadata key that holds an unsaved line item's charge path.
	sourceKey = "source"
)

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
		if c.isBillable(ch) {
			sources = append(sources, c.catalog.chargePath(i))
		}
	}

	sub, err := draftSubscription(ctx, req, sources)
	if ierr.IsValidation(err) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	pobs, err := c.draftPOBs(ctx, contract, req, sources, validations)
	if err != nil {
		return nil, err
	}
	resp.Invoices, err = c.draftInvoices(ctx, sub)
	if err != nil {
		return nil, err
	}

	addScheduleMonths(resp, sub, pobs)
	return resp, nil
}

// draftSubscription is the unsaved subscription, with its line items and prices, that the request would create.
func draftSubscription(ctx context.Context, req *dto.CompleteDraftRequest, sources []string) (*subscription.Subscription, error) {
	var lineItems []dto.CreateSubscriptionLineItemRequest
	for i, charge := range req.Charges {
		charge.Metadata = map[string]string{sourceKey: sources[i]}
		items, err := chargeLineItems(req, i, charge, charge.ProductID)
		if err != nil {
			return nil, err
		}
		lineItems = append(lineItems, items...)
	}

	subReq, err := subscriptionRequest(req, req.CustomerID, lineItems)
	if err != nil {
		return nil, err
	}
	subReq.ApplyDefaults()
	subReq.Timezone = req.Timezone
	sub := subReq.ToSubscription(ctx)

	for _, item := range lineItems {
		priceReq := item.Price.ToCreatePriceRequest(sub)
		price, err := priceReq.ToPrice(ctx)
		if err != nil {
			return nil, err
		}
		item.PriceID = price.ID
		line := item.ToSubscriptionLineItem(ctx, dto.LineItemParams{
			Subscription: &dto.SubscriptionResponse{Subscription: sub},
			Price:        &dto.PriceResponse{Price: price},
			EntityType:   types.SubscriptionLineItemEntityTypeSubscription,
		})
		line.Price = price
		sub.LineItems = append(sub.LineItems, line)
	}
	return sub, nil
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

// draftInvoices puts each period's advance charges on the invoice at its start and its arrears on the one at its end.
func (c *contractIngestService) draftInvoices(ctx context.Context, sub *subscription.Subscription) ([]*dto.ContractScheduleInvoice, error) {
	periods, err := types.CalculateBillingPeriods(&types.CalculateBillingPeriodsParams{
		InitialPeriodStart: sub.StartDate,
		EndDate:            sub.EndDate,
		Anchor:             sub.BillingAnchor,
		PeriodCount:        sub.BillingPeriodCount,
		BillingPeriod:      sub.BillingPeriod,
		Timezone:           sub.Timezone,
	})
	if err != nil {
		return nil, err
	}

	loc := types.LoadTimezone(sub.Timezone)
	invoices := []*dto.ContractScheduleInvoice{{Date: utils.LocalDay(sub.StartDate, loc).Format(dateLayout)}}
	for i, period := range periods {
		invoices = append(invoices, &dto.ContractScheduleInvoice{Date: utils.LocalDay(period.End, loc).Format(dateLayout)})
		items := c.billing.ClassifyLineItems(&dto.ClassifyLineItemsParams{Subscription: sub, CurrentPeriodStart: period.Start, CurrentPeriodEnd: period.End})

		if err := c.addScheduleLines(ctx, invoices[i], sub, items.CurrentPeriodAdvance, period); err != nil {
			return nil, err
		}
		if err := c.addScheduleLines(ctx, invoices[i+1], sub, items.CurrentPeriodArrear, period); err != nil {
			return nil, err
		}
	}

	// Billing skips an invoice that comes to 0.
	return lo.Reject(invoices, func(inv *dto.ContractScheduleInvoice, _ int) bool { return inv.Total.IsZero() }), nil
}

func (c *contractIngestService) addScheduleLines(ctx context.Context, inv *dto.ContractScheduleInvoice, sub *subscription.Subscription, items []*subscription.SubscriptionLineItem, period types.Period) error {
	billed := *sub
	billed.LineItems = items
	charges, err := c.billing.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &billed, PeriodStart: period.Start, PeriodEnd: period.End})
	if err != nil {
		return err
	}

	sources := map[string]string{}
	for _, item := range items {
		sources[item.ID] = item.Metadata[sourceKey]
	}
	loc := types.LoadTimezone(sub.Timezone)
	for _, line := range charges.LineItems {
		inv.Lines = append(inv.Lines, dto.ContractScheduleLine{
			Source:      sources[lo.FromPtr(line.SubscriptionLineItemID)],
			PeriodStart: utils.LocalDay(*line.PeriodStart, loc).Format(dateLayout),
			PeriodEnd:   utils.LocalDay(line.PeriodEnd.Add(-time.Second), loc).Format(dateLayout),
			Amount:      line.Amount,
		})
	}
	inv.Total = inv.Total.Add(charges.TotalAmount)
	return nil
}

// addScheduleMonths fills the months and totals, from the term's first month to its last or the last invoice's.
func addScheduleMonths(resp *dto.ContractSchedulesResponse, sub *subscription.Subscription, pobs map[string]*domainPOB.PerformanceObligation) {
	loc := types.LoadTimezone(sub.Timezone)
	lastDay := utils.LocalDay(*sub.EndDate, loc).AddDate(0, 0, -1)
	if n := len(resp.Invoices); n > 0 && resp.Invoices[n-1].Date[:len(monthLayout)] > lastDay.Format(monthLayout) {
		lastDay = lastDay.AddDate(0, 0, 1)
	}

	byPeriod := map[string]*dto.ContractScheduleMonth{}
	for _, month := range utils.Months(utils.LocalDay(sub.StartDate, loc), lastDay) {
		m := &dto.ContractScheduleMonth{
			Period:             month.Format(monthLayout),
			InvoicedBySource:   map[string]decimal.Decimal{},
			RecognizedBySource: map[string]decimal.Decimal{},
		}
		start := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, loc)
		m.ARR = monthARR(sub, start)
		addMonthRevenue(m, pobs, start, sub.Currency)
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
		}
	}
}

func monthARR(sub *subscription.Subscription, start time.Time) decimal.Decimal {
	arr := decimal.Zero
	for _, item := range sub.LineItems {
		started := item.StartDate.Before(start.AddDate(0, 1, 0))
		ended := !item.EndDate.IsZero() && !item.EndDate.After(start)
		if item.IsOneTime() || !started || ended {
			continue
		}
		arr = arr.Add(types.Annualize(item.Price.Amount.Mul(item.Quantity), item.BillingPeriod, item.BillingPeriodCount))
	}
	return types.RoundToCurrencyPrecision(arr, sub.Currency)
}

// addMonthRevenue rounds both cumulative amounts before subtracting, as recognition does.
func addMonthRevenue(m *dto.ContractScheduleMonth, pobs map[string]*domainPOB.PerformanceObligation, start time.Time, currency string) {
	for source, p := range pobs {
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
